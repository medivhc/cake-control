package fwdstack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

// DefaultBackups 是保留的历史配置份数（DESIGN §6.3 要求最近 5 版）。
const DefaultBackups = 5

const cacheSize = 16

// Renderer 是 fwdstack render_only 适配器。
type Renderer struct {
	mu         sync.Mutex
	path       string
	backups    int
	validator  func([]byte) error
	generation uint64
	lastLink   string
	cache      map[string]public.ApplyResult
	cacheOrder []string
}

// NewRenderer 创建渲染器；path 是 fwdstack 配置文件。
func NewRenderer(path string) *Renderer {
	return &Renderer{
		path:      path,
		backups:   DefaultBackups,
		validator: validateRendered,
		cache:     make(map[string]public.ApplyResult),
	}
}

// SetValidator 注入宿主的 fwdstack config.Load 校验器；nil 恢复默认校验。
func (r *Renderer) SetValidator(fn func([]byte) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fn == nil {
		r.validator = validateRendered
		return
	}
	r.validator = fn
}

// Name 实现 dataplane.DataPlane。
func (r *Renderer) Name() string { return "fwdstack" }

// Capabilities 实现 dataplane.DataPlane：只声明 config-render，不宣称热更。
func (r *Renderer) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	_ = ctx
	return apiv1.Capabilities{
		Name:        "fwdstack",
		Version:     "unknown",
		Proto:       public.ProtoVersion,
		Features:    []string{"config-render"},
		Limitations: []string{"render-only", "requires-restart"},
	}, nil
}

// Apply 只改 cake-control 拥有的子树，原子写 + 5 版备份，成功返回
// RequiresRestart=true；从不宣称无损热更。
func (r *Renderer) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	_ = ctx
	if err := req.Validate(); err != nil {
		return public.ApplyResult{}, err
	}
	if req.Config.Fwdstack == nil {
		return public.ApplyResult{}, fmt.Errorf("%w: fwdstack config is required", public.ErrRejected)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if prev, ok := r.cache[req.IdempotencyKey]; ok {
		return prev, nil
	}
	if req.ExpectedGeneration != 0 && req.ExpectedGeneration != r.generation {
		return public.ApplyResult{}, fmt.Errorf("%w: fwdstack generation %d, expected %d",
			public.ErrConflict, r.generation, req.ExpectedGeneration)
	}

	current, err := os.ReadFile(r.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return public.ApplyResult{}, fmt.Errorf("%w: fwdstack config %s not found", public.ErrRejected, r.path)
		}
		return public.ApplyResult{}, fmt.Errorf("%w: read %s: %v", public.ErrUnavailable, r.path, err)
	}
	rendered, err := render(current, req.Config)
	if err != nil {
		return public.ApplyResult{}, err
	}
	if r.validator != nil {
		if err := r.validator(rendered); err != nil {
			return public.ApplyResult{}, fmt.Errorf("%w: rendered config is invalid: %v", public.ErrRejected, err)
		}
	}
	if !req.DryRun {
		if err := r.writeWithBackup(current, rendered); err != nil {
			return public.ApplyResult{}, err
		}
		r.generation = req.Generation
		r.lastLink = req.Config.Link
	}

	res := public.ApplyResult{
		Accepted:          true,
		AppliedGeneration: req.Generation,
		RequiresRestart:   true,
		Warnings:          []string{"fwdstack is render-only; restart fwdstack to activate the rendered config"},
	}
	if !req.DryRun {
		r.remember(req.IdempotencyKey, res)
	}
	return res, nil
}

// Snapshot 实现 dataplane.DataPlane：只反映渲染文件状态，不伪造流量计数。
func (r *Renderer) Snapshot(ctx context.Context) (public.Snapshot, error) {
	_ = ctx
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := public.Snapshot{
		Name:       "fwdstack",
		Generation: r.generation,
		At:         time.Now(),
		Health:     public.HealthUnavailable,
		Links:      map[string]public.LinkStats{},
	}
	if info, err := os.Stat(r.path); err == nil && info.Mode().IsRegular() {
		snap.Health = public.HealthHealthy
	}
	if r.lastLink != "" {
		snap.Links[r.lastLink] = public.LinkStats{Name: r.lastLink, Up: snap.Health == public.HealthHealthy}
	}
	return snap, nil
}

// Subscribe 不适用。
func (r *Renderer) Subscribe(ctx context.Context) (<-chan public.Event, error) {
	_ = ctx
	return nil, public.ErrUnsupported
}

// Close 无持久连接。
func (r *Renderer) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return nil
}

func (r *Renderer) remember(key string, res public.ApplyResult) {
	if _, ok := r.cache[key]; !ok {
		r.cacheOrder = append(r.cacheOrder, key)
		if len(r.cacheOrder) > cacheSize {
			oldest := r.cacheOrder[0]
			r.cacheOrder = r.cacheOrder[1:]
			delete(r.cache, oldest)
		}
	}
	r.cache[key] = res
}

func (r *Renderer) writeWithBackup(current, rendered []byte) error {
	mode := os.FileMode(0o600)
	if info, err := os.Stat(r.path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := r.rotateBackups(current, mode); err != nil {
		return err
	}
	if err := writeAtomic(r.path, rendered, mode); err != nil {
		return fmt.Errorf("%w: write %s: %v", public.ErrUnavailable, r.path, err)
	}
	return nil
}

// rotateBackups 把 .bak.1 视为最新版本，最多保留 backups 份。
func (r *Renderer) rotateBackups(current []byte, mode os.FileMode) error {
	if r.backups <= 0 {
		return nil
	}
	for i := r.backups; i > 1; i-- {
		src := fmt.Sprintf("%s.bak.%d", r.path, i-1)
		dst := fmt.Sprintf("%s.bak.%d", r.path, i)
		if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: rotate backup %s: %v", public.ErrUnavailable, src, err)
		}
	}
	if err := writeFileSync(fmt.Sprintf("%s.bak.1", r.path), current, mode); err != nil {
		return fmt.Errorf("%w: write backup: %v", public.ErrUnavailable, err)
	}
	return nil
}

// render 只修改 ifaces[].queue / queues[] 中属于 cake-control 的键。
func render(current []byte, cfg public.Config) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(current, &doc); err != nil {
		return nil, fmt.Errorf("%w: parse fwdstack config: %v", public.ErrRejected, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: fwdstack config must be a YAML mapping", public.ErrRejected)
	}
	root := doc.Content[0]
	kind := cfg.Fwdstack.QueueKind
	if kind == "" {
		kind = "cake"
	}
	if kind != "cake" {
		return nil, fmt.Errorf("%w: unsupported queue kind %q", public.ErrRejected, kind)
	}

	changed := false
	if list := mappingValue(root, "ifaces"); list != nil && list.Kind == yaml.SequenceNode {
		if item := findLinkNode(list, cfg.Link); item != nil {
			applyQueue(item, kind, cfg.Fwdstack)
			changed = true
		}
	}
	if list := mappingValue(root, "queues"); list != nil && list.Kind == yaml.SequenceNode {
		if item := findLinkNode(list, cfg.Link); item != nil {
			applyQueue(item, kind, cfg.Fwdstack)
			changed = true
		}
	}
	if !changed {
		return nil, fmt.Errorf("%w: link %q is not present in ifaces[] or queues[]", public.ErrRejected, cfg.Link)
	}

	var out []byte
	buf := &yamlBuffer{}
	enc := yaml.NewEncoder(buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("%w: encode fwdstack config: %v", public.ErrRejected, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("%w: close encoder: %v", public.ErrRejected, err)
	}
	out = buf.Bytes()
	return out, nil
}

func applyQueue(item *yaml.Node, kind string, cfg *public.FwdstackConfig) {
	if item.Kind != yaml.MappingNode {
		return
	}
	queue := mappingValue(item, "queue")
	if queue == nil || queue.Kind != yaml.MappingNode {
		queue = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMapping(item, "queue", queue)
	}
	setMapping(queue, "kind", scalar(kind, "!!str"))
	if cfg.QueueLimit > 0 {
		setMapping(queue, "limit", scalar(fmt.Sprint(cfg.QueueLimit), "!!int"))
	}
	if len(cfg.Raw) > 0 {
		raw := mappingValue(queue, "raw")
		if raw == nil || raw.Kind != yaml.MappingNode {
			raw = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setMapping(queue, "raw", raw)
		}
		for k, v := range cfg.Raw {
			setMapping(raw, k, scalar(v, "!!str"))
		}
	}
}

func findLinkNode(list *yaml.Node, link string) *yaml.Node {
	for _, item := range list.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		for _, key := range []string{"name", "link", "id"} {
			if v := mappingValue(item, key); v != nil && v.Value == link {
				return item
			}
		}
	}
	return nil
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setMapping(m *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = value
			return
		}
	}
	m.Content = append(m.Content, scalar(key, "!!str"), value)
}

func scalar(value, tag string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
}

// validateRendered 是默认校验：YAML 可解析且受控队列存在。
// 宿主可用 SetValidator 注入 fwdstack config.Load。
func validateRendered(data []byte) error {
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	if _, ok := root["ifaces"]; !ok {
		if _, ok := root["queues"]; !ok {
			return errors.New("missing ifaces[]/queues[]")
		}
	}
	return nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".fwdstack-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func writeFileSync(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// yamlBuffer 适配 yaml.Encoder 的 io.Writer。
type yamlBuffer struct{ buf []byte }

func (b *yamlBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *yamlBuffer) Bytes() []byte { return b.buf }
