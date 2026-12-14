package fwdstack

import (
	"context"
	"errors"
	"sync"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

// ErrNotImplemented 表示 W-11 渲染尚未实现。
var ErrNotImplemented = errors.New("fwdstack: W-11 render not implemented")

// Renderer 是 render_only 适配器。
type Renderer struct {
	mu   sync.Mutex
	path string
}

// NewRenderer 创建渲染器；path 是 fwdstack 配置文件。
func NewRenderer(path string) *Renderer { return &Renderer{path: path} }

// Name 实现 dataplane.DataPlane。
func (r *Renderer) Name() string { return "fwdstack" }

// Capabilities 实现 dataplane.DataPlane：只声明 config-render。
func (r *Renderer) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	_ = ctx
	return apiv1.Capabilities{
		Name:     "fwdstack",
		Version:  "unknown",
		Proto:    1,
		Features: []string{"config-render"},
	}, nil
}

// Apply 实现 dataplane.DataPlane。
// TODO(W-11): 只改 cake-control 拥有的子树，保留其它字段；原子写 + 5 版备份；
// 校验失败不落盘；成功返回 RequiresRestart=true。
func (r *Renderer) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	_, _ = ctx, req
	return public.ApplyResult{}, ErrNotImplemented
}

// Snapshot 实现 dataplane.DataPlane。
// TODO(W-11): 读取渲染结果与 fwdstack 只读状态。
func (r *Renderer) Snapshot(ctx context.Context) (public.Snapshot, error) {
	_ = ctx
	return public.Snapshot{}, ErrNotImplemented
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
