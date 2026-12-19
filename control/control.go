package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/config"
	dpreg "github.com/medivhc/cake-control/internal/dataplane"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/policy"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/rules"
	"github.com/medivhc/cake-control/internal/server"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/telemetry"
)

// ErrInvalidPolicy 表示策略 JSON 未通过解码/校验。
var ErrInvalidPolicy = errors.New("control: invalid policy")

// ErrInvalidAutorateMode 表示 POST /v1/autorate 的 mode 不在允许枚举内。
var ErrInvalidAutorateMode = errors.New("control: invalid autorate mode")

// Clock 是公共库可注入的时钟接口；只引用标准库类型，不泄漏 internal。
// 在本模块内传入 clock.VirtualClock 时可同时驱动内部定时器；外部实现
// 至少提供 Now/Since/After，内部定时器会退化为基于 After 的适配器。
type Clock interface {
	Now() time.Time
	Since(time.Time) time.Duration
	After(time.Duration) <-chan time.Time
}

// Options 是公共库初始化参数。
type Options struct {
	DBPath    string
	DataPlane dataplane.DataPlane // 进程内实现；nil 时仅管理策略
	// Autorate 为 true 时 Start 启动后台 autorate tick；默认 false。
	// 策略本身默认 autorate=off，只有显式开启模式后才改速率。
	Autorate bool
	// Clock 可选，测试注入虚拟时钟；nil 使用系统时钟。
	Clock Clock
	// Tick 是后台维护与 autorate tick 周期；<=0 使用 250ms。
	Tick time.Duration
	// ApplyTimeout 是策略 apply 超时；<=0 使用 reconcile 默认 5s。
	ApplyTimeout time.Duration
	// RequireDataPlane 控制 /v1/readyz 是否要求至少一个数据面在线；nil
	// 默认要求（DESIGN §11.2），显式 false 用于纯策略/嵌入式无数据面模式。
	RequireDataPlane *bool
	// Retention 覆盖本地历史数据保留天数；nil 或字段 <=0 使用 DESIGN 默认值。
	Retention *RetentionPolicy
}

type publicClockAdapter struct{ c Clock }

func (a publicClockAdapter) Now() time.Time                  { return a.c.Now() }
func (a publicClockAdapter) Since(t time.Time) time.Duration { return a.c.Since(t) }
func (a publicClockAdapter) After(d time.Duration) <-chan time.Time {
	return a.c.After(d)
}
func (a publicClockAdapter) NewTimer(d time.Duration) clock.Timer {
	t := &afterTimer{c: a.c, ch: make(chan time.Time, 1)}
	t.Reset(d)
	return t
}

// afterTimer 把 Clock.After 适配为内部 clock.Timer；仅用于外部最小 Clock 实现。
type afterTimer struct {
	c      Clock
	mu     sync.Mutex
	ch     chan time.Time
	gen    uint64
	active bool
}

func (t *afterTimer) C() <-chan time.Time { return t.ch }

func (t *afterTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	was := t.active
	t.active = false
	t.gen++
	return was
}

func (t *afterTimer) Reset(d time.Duration) bool {
	t.mu.Lock()
	was := t.active
	t.gen++
	gen := t.gen
	t.active = true
	t.mu.Unlock()
	ch := t.c.After(d)
	go func() {
		<-ch
		t.mu.Lock()
		if !t.active || t.gen != gen {
			t.mu.Unlock()
			return
		}
		t.active = false
		t.mu.Unlock()
		select {
		case t.ch <- t.c.Now():
		default:
		}
	}()
	return was
}

// Controller 是嵌入式控制面。
type Controller struct {
	clock      clock.Clock
	store      store.Store
	dataplane  dataplane.DataPlane
	reconciler *reconcile.Reconciler
	events     *event.Bus
	autorate   bool
	tick       time.Duration

	ar          *autorate.Controller
	arMu        sync.Mutex
	arOverrides map[string]autorate.Mode
	arLast      map[string]arLastState
	arSeq       uint64

	bgMu     sync.Mutex
	arCancel context.CancelFunc
	bgCancel context.CancelFunc
	arWG     sync.WaitGroup
	bgWG     sync.WaitGroup

	reconcileNext    time.Time
	reconcileDelay   time.Duration
	lastReconcileErr string

	dbPath           string
	requireDataPlane bool
	telemetry        *telemetry.Collector
	registry         *dpreg.Registry
	readOnly         bool
	retention        RetentionPolicy
	retCancel        context.CancelFunc
	retWG            sync.WaitGroup
	lastVacuum       time.Time

	rulesMu       sync.RWMutex
	program       *rules.Program
	ownerMissBase uint64
}

type arLastState struct {
	State    string
	RateBps  uint64
	Disabled bool
}

// New 打开数据库、迁移并装配 reconciler。
// 启动/降级 reconcile、telemetry 轮询与 autorate 后台循环由 Start 接线；
// last_good.json fail-static 尚未实现，DB 损坏会在 New 显式返回错误。
func New(opts Options) (*Controller, error) {
	if opts.DBPath == "" {
		return nil, errors.New("control: DBPath is required")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: opts.DBPath})
	if err != nil {
		return newLastGoodController(opts, err)
	}
	if err := st.Migrate(ctx); err != nil {
		_ = st.Close()
		return newLastGoodController(opts, err)
	}
	var dps []dataplane.DataPlane
	if opts.DataPlane != nil {
		dps = append(dps, opts.DataPlane)
	}
	clk := resolveClock(opts.Clock)
	tick := opts.Tick
	if tick <= 0 {
		tick = autorate.DefaultTick
	}
	tm := telemetry.New()
	tm.SetDBPath(opts.DBPath)
	bus := event.NewBus()
	bus.SetObserver(func(e event.Event) {
		tm.ObserveEvent(e.Kind, e.Severity, e.At)
	})
	reg := dpreg.NewRegistry()
	reg.SetEventBus(bus)
	if opts.DataPlane != nil {
		if err := reg.Register(opts.DataPlane); err != nil {
			_ = st.Close()
			return nil, err
		}
	}
	requireDataPlane := true
	if opts.RequireDataPlane != nil {
		requireDataPlane = *opts.RequireDataPlane
	}
	reconciler := reconcile.New(clk, dps, st, bus)
	reconciler.SetMetrics(tm)
	if opts.ApplyTimeout > 0 {
		reconciler.SetTimeouts(opts.ApplyTimeout, 0)
	}
	c := &Controller{
		clock:            clk,
		store:            st,
		dataplane:        opts.DataPlane,
		reconciler:       reconciler,
		events:           bus,
		autorate:         opts.Autorate,
		tick:             tick,
		ar:               autorate.New(clk, nil),
		arOverrides:      make(map[string]autorate.Mode),
		arLast:           make(map[string]arLastState),
		dbPath:           opts.DBPath,
		requireDataPlane: requireDataPlane,
		telemetry:        tm,
		registry:         reg,
		retention:        normalizeRetention(opts.Retention),
	}
	reconciler.SetOnApplied(c.lastGoodApplied)
	return c, nil
}

func resolveClock(c Clock) clock.Clock {
	if c == nil {
		return clock.New()
	}
	if vc, ok := c.(clock.Clock); ok {
		return vc
	}
	return publicClockAdapter{c: c}
}

// newLastGoodController 在 SQLite 不可打开/迁移失败时加载同目录 last_good.json，
// 进入 degraded_readonly：不连接/修改数据面，拒绝写 API，只提供只读状态展示。
func newLastGoodController(opts Options, dbErr error) (*Controller, error) {
	lg, lgErr := store.ReadLastGood(opts.DBPath)
	if lgErr != nil {
		return nil, errors.Join(dbErr, lgErr)
	}
	clk := resolveClock(opts.Clock)
	tick := opts.Tick
	if tick <= 0 {
		tick = autorate.DefaultTick
	}
	tm := telemetry.New()
	tm.SetDBPath(opts.DBPath)
	bus := event.NewBus()
	bus.SetObserver(func(e event.Event) {
		tm.ObserveEvent(e.Kind, e.Severity, e.At)
	})
	fallback := store.NewLastGoodStore(lg, dbErr.Error())
	reconciler := reconcile.New(clk, nil, fallback, bus)
	reconciler.SetMetrics(tm)
	reconciler.SetDegradedReadonly("database unavailable; degraded read-only: " + dbErr.Error())
	requireDataPlane := true
	if opts.RequireDataPlane != nil {
		requireDataPlane = *opts.RequireDataPlane
	}
	return &Controller{
		clock:            clk,
		store:            fallback,
		reconciler:       reconciler,
		events:           bus,
		autorate:         opts.Autorate,
		tick:             tick,
		ar:               autorate.New(clk, nil),
		arOverrides:      make(map[string]autorate.Mode),
		arLast:           make(map[string]arLastState),
		dbPath:           opts.DBPath,
		requireDataPlane: requireDataPlane,
		telemetry:        tm,
		registry:         dpreg.NewRegistry(),
		readOnly:         true,
		retention:        normalizeRetention(opts.Retention),
	}, nil
}

// Start 启动后台维护任务：
//   - 读取当前 active_state，对 pending/degraded 代际做一次启动对账
//     （数据面不在线时进入 degraded 并后台退避重试，不崩溃）；
//   - 周期轮询数据面 Snapshot 到 telemetry（W-14）；
//   - Options.Autorate=true 时启动 autorate tick 循环（daemon 启用；
//     策略级 autorate 默认 off，显式切换模式后才调整速率）。
func (c *Controller) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.readOnly {
		return nil
	}
	if c.dataplane != nil {
		c.bgMu.Lock()
		if c.bgCancel == nil {
			loopCtx, cancel := context.WithCancel(ctx)
			c.bgCancel = cancel
			c.bgWG.Add(1)
			c.bgMu.Unlock()

			c.pollTelemetry(loopCtx)
			if err := c.tryReconcile(loopCtx, true); err != nil {
				c.publishEvent("reconcile.failed", "", "warn", err.Error())
			}
			go c.maintenanceLoop(loopCtx)
		} else {
			c.bgMu.Unlock()
		}
	}
	if c.autorate && c.dataplane != nil {
		c.bgMu.Lock()
		if c.arCancel == nil {
			arCtx, cancel := context.WithCancel(ctx)
			c.arCancel = cancel
			c.arWG.Add(1)
			c.bgMu.Unlock()
			go c.autorateLoop(arCtx)
		} else {
			c.bgMu.Unlock()
		}
	}
	c.startRetention(ctx)
	return nil
}

func (c *Controller) maintenanceLoop(ctx context.Context) {
	defer c.bgWG.Done()
	timer := c.clock.NewTimer(c.tick)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C():
			c.pollTelemetry(ctx)
			if err := c.tryReconcile(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
				c.publishEvent("reconcile.failed", "", "warn", err.Error())
			}
			timer.Reset(c.tick)
		}
	}
}

func (c *Controller) pollTelemetry(ctx context.Context) {
	if c.dataplane == nil || c.telemetry == nil {
		return
	}
	if snap, err := c.dataplane.Snapshot(ctx); err == nil {
		c.telemetry.Observe(snap)
	}
	c.syncObservability()
}

// syncObservability 把 reconciler/规则程序的当前状态同步到 Prometheus 指标。
// 不访问网络、不阻塞热路径；由控制面操作与后台维护循环调用。
func (c *Controller) syncObservability() {
	if c.telemetry == nil {
		return
	}
	if c.reconciler != nil {
		st := c.reconciler.Status()
		c.telemetry.SetGenerations(st.Generation, st.AppliedGeneration)
	}
	c.rulesMu.RLock()
	p := c.program
	baseMiss := c.ownerMissBase
	c.rulesMu.RUnlock()
	if p == nil {
		c.telemetry.SetDNSEntries("default", 0)
		return
	}
	c.telemetry.SetPolicyRules(p.PolicyID, len(p.Rules))
	// owner_miss_total 是进程级单调计数：替换程序时把旧程序的 miss 累加到基数。
	c.telemetry.SetOwnerMiss(runtime.GOOS, baseMiss+p.OwnerMissCount())
	if p.DNS != nil {
		c.telemetry.SetDNSEntries("default", p.DNS.Len())
	} else {
		c.telemetry.SetDNSEntries("default", 0)
	}
}

func (c *Controller) recordAutorateMetric(link string, st store.AutorateState) {
	if c.telemetry == nil || link == "" {
		return
	}
	c.telemetry.SetAutorate(link, st.State, st.RateBps, st.PeakBps)
}

func (c *Controller) tryReconcile(ctx context.Context, force bool) error {
	if c.dataplane == nil {
		return nil
	}
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	c.bgMu.Lock()
	next := c.reconcileNext
	c.bgMu.Unlock()
	if !force && !next.IsZero() && now.Before(next) {
		return nil
	}
	err := c.reconcilePending(ctx)
	c.syncObservability()
	c.bgMu.Lock()
	if err != nil {
		delay := c.reconcileDelay
		if delay <= 0 {
			delay = c.tick * 4
			if delay < time.Second {
				delay = time.Second
			}
		} else if delay < 30*time.Second {
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
		}
		c.reconcileDelay = delay
		c.reconcileNext = now.Add(delay)
		prev := c.lastReconcileErr
		c.lastReconcileErr = err.Error()
		c.bgMu.Unlock()
		if prev != err.Error() {
			// 事件发布不阻塞维护循环；详细状态已由 store.MarkDegraded 持久化。
			_ = prev
		}
		return err
	}
	c.reconcileDelay = 0
	c.reconcileNext = time.Time{}
	c.lastReconcileErr = ""
	c.bgMu.Unlock()
	return nil
}

// reconcilePending 重新应用当前 desired generation（启动恢复/降级重试）。
// 只处理 pending/degraded 代际；failed 需人工处理，不自动覆盖 last_good。
func (c *Controller) reconcilePending(ctx context.Context) error {
	if c.dataplane == nil {
		return nil
	}
	active, err := c.store.Active(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if active.Generation == 0 || active.PolicyID == "" || active.Revision <= 0 {
		return nil
	}
	switch active.Status {
	case store.StatusPending, store.StatusDegraded:
	default:
		return nil
	}
	doc, err := c.store.GetRevision(ctx, active.PolicyID, active.Revision)
	if err != nil {
		return fmt.Errorf("control: reconcile revision: %w", err)
	}
	caps, err := c.dataplane.Capabilities(ctx)
	if err != nil {
		msg := fmt.Sprintf("reconcile: dataplane capabilities: %v", err)
		_ = c.store.MarkDegraded(ctx, active.Generation, msg)
		return fmt.Errorf("control: reconcile capabilities: %w", err)
	}
	compiled, diags := policy.Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			msg := fmt.Sprintf("reconcile: %s: %s", d.Code, d.Message)
			_ = c.store.MarkFailed(ctx, active.Generation, msg)
			return fmt.Errorf("%w: %s", ErrInvalidPolicy, msg)
		}
	}
	c.setProgram(compiled.Program)
	if active.AppliedGeneration == active.Generation && caps.Generation == active.Generation {
		return c.store.MarkApplied(ctx, active.Generation, active.DesiredHash, store.StatusApplied, "")
	}
	plan := c.buildPlan(uint64(active.Generation), active.DesiredHash, active.PolicyID, active.Revision, doc, compiled, caps, "reconcile")
	if err := c.reconciler.Apply(ctx, plan); err != nil {
		return err
	}
	c.syncObservability()
	c.syncAutoratePolicies(ctx, doc, compiled, c.clock.Now())
	return nil
}

func (c *Controller) autorateLoop(ctx context.Context) {
	defer c.arWG.Done()
	timer := c.clock.NewTimer(c.tick)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C():
			if _, err := c.stepAutorate(ctx); err != nil && !errors.Is(err, context.Canceled) {
				c.publishEvent("autorate.tick_failed", "", "warn", err.Error())
			}
			timer.Reset(c.tick)
		}
	}
}

func (c *Controller) stopAutorate() {
	c.bgMu.Lock()
	if c.arCancel != nil {
		c.arCancel()
		c.arCancel = nil
	}
	c.bgMu.Unlock()
	c.arWG.Wait()
}

func (c *Controller) stopMaintenance() {
	c.bgMu.Lock()
	if c.bgCancel != nil {
		c.bgCancel()
		c.bgCancel = nil
	}
	c.bgMu.Unlock()
	c.bgWG.Wait()
}

// Close 按“先停写、再停后台、最后关闭数据面/DB”的顺序关闭。
func (c *Controller) Close(ctx context.Context) error {
	_ = ctx
	c.stopAutorate()
	c.stopRetention()
	c.stopMaintenance()
	c.events.Close()
	var errs []error
	if c.dataplane != nil {
		if err := c.dataplane.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.store.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Handler 返回绑定当前控制器、store、reconciler、telemetry 与 registry 的
// HTTP handler。认证/传输（Unix socket、named pipe 或显式 TCP）由 server.Listen
// 在监听阶段施加。导出签名只使用标准库类型，不泄漏 internal 类型。
func (c *Controller) Handler(version, commit string) http.Handler {
	srv := server.New(config.Config{DBPath: c.dbPath, RequireDataPlane: c.requireDataPlane}, server.Deps{
		Version:   version,
		Commit:    commit,
		Store:     c.store,
		Reconcile: c.reconciler,
		Telemetry: c.telemetry,
		Registry:  c.registry,
		Activator: c,
		Autorate:  c,
		Events:    c.events,
	})
	return srv.Handler()
}

// ApplyPolicyJSON 校验并保存一份策略 revision；是否激活由独立方法完成
// （与 API 的 POST /policies 一致）。
func (c *Controller) ApplyPolicyJSON(doc []byte) (apiv1.ApplyResult, error) {
	parsed, err := apiv1.DecodeDocument(doc)
	if err != nil {
		return apiv1.ApplyResult{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	caps := apiv1.Capabilities{}
	if c.dataplane != nil {
		if got, err := c.dataplane.Capabilities(context.Background()); err == nil {
			caps = got
		}
	}
	_, diags := policy.Compile(parsed, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, Diagnostics: diags}, ErrInvalidPolicy
		}
	}
	rev, err := c.store.SaveRevision(context.Background(), parsed, "control")
	if err != nil {
		return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, Diagnostics: diags}, err
	}
	return apiv1.ApplyResult{
		APIVersion:  apiv1.APIVersion,
		ID:          rev.PolicyID,
		Revision:    rev.Revision,
		Hash:        rev.Hash,
		Diagnostics: diags,
	}, nil
}

// StateJSON 返回当前 desired/applied 状态。
func (c *Controller) StateJSON() ([]byte, error) {
	st := c.reconciler.Status()
	return json.Marshal(map[string]any{
		"apiVersion":         apiv1.APIVersion,
		"generation":         st.Generation,
		"applied_generation": st.AppliedGeneration,
		"status":             st.State,
		"last_error":         st.LastError,
		"requires_restart":   st.RequiresRestart,
	})
}

// SetAutorate 切换单链路 autorate 模式并持久化状态。
// 模式只在该链路所属策略存在时允许修改；off 表示显式关闭。
func (c *Controller) SetAutorate(link string, mode string) error {
	if strings.TrimSpace(link) == "" {
		return errors.New("control: link is required")
	}
	m, err := parseAutorateMode(mode)
	if err != nil {
		return err
	}
	ctx := context.Background()
	doc, err := c.policyDocForLink(ctx, link)
	if err != nil {
		return err
	}
	compiled, err := c.compileDoc(ctx, doc)
	if err != nil {
		return err
	}
	cfg, ok := compiled.Autorate[link]
	if !ok {
		return fmt.Errorf("%w: %q", autorate.ErrUnknownLink, link)
	}
	cl, ok := compiled.Links[link]
	if !ok {
		return fmt.Errorf("%w: %q", autorate.ErrUnknownLink, link)
	}

	c.arMu.Lock()
	c.arOverrides[link] = m
	delete(c.arLast, link)
	c.arMu.Unlock()

	c.ar.SetPolicy(link, autoratePolicy(m, cfg))
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	st, err := c.saveAutorateState(ctx, link, m, cfg, cl, nil, now)
	if err != nil {
		return err
	}
	c.recordAutorateMetric(link, st)
	detail, _ := json.Marshal(map[string]any{"mode": string(m)})
	msg := fmt.Sprintf("link %s autorate mode set to %s", link, m)
	_ = c.store.AppendEvent(ctx, store.Event{
		At: now, Severity: "info", Code: "autorate.mode", Message: msg,
		LinkID: link, DetailJSON: string(detail),
	})
	c.events.Publish(event.Event{At: now, Kind: "autorate.mode", Severity: "info", Link: link, Message: msg})
	return nil
}

func parseAutorateMode(mode string) (autorate.Mode, error) {
	m := autorate.Mode(strings.ToLower(strings.TrimSpace(mode)))
	switch m {
	case autorate.ModeOff, autorate.ModeCakeIngress, autorate.ModeCoDel, autorate.ModeHybrid:
		return m, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidAutorateMode, mode)
	}
}

// AutorateConsecutiveFailures 返回当前 autorate 连续 apply 失败链路计数，
// 供 /v1/readyz 联合健康检查使用（无失败时为空）。
func (c *Controller) AutorateConsecutiveFailures() map[string]int {
	if c == nil || c.ar == nil {
		return nil
	}
	return c.ar.ConsecutiveApplyFailures()
}

func (c *Controller) policyDocForLink(ctx context.Context, link string) (policy.Document, error) {
	if active, err := c.store.Active(ctx); err == nil && active.PolicyID != "" && active.Revision > 0 {
		if doc, getErr := c.store.GetRevision(ctx, active.PolicyID, active.Revision); getErr == nil && docHasLink(doc, link) {
			return doc, nil
		}
	}
	policies, err := c.store.ListPolicies(ctx, false)
	if err != nil {
		return policy.Document{}, err
	}
	for _, p := range policies {
		if p.LatestRevision <= 0 {
			continue
		}
		doc, err := c.store.GetRevision(ctx, p.ID, p.LatestRevision)
		if err != nil {
			continue
		}
		if docHasLink(doc, link) {
			return doc, nil
		}
	}
	return policy.Document{}, fmt.Errorf("%w: %q", autorate.ErrUnknownLink, link)
}

func docHasLink(doc policy.Document, link string) bool {
	for _, l := range doc.Links {
		if l.Link == link {
			return true
		}
	}
	return false
}

func (c *Controller) compileDoc(ctx context.Context, doc policy.Document) (policy.Compiled, error) {
	caps := apiv1.Capabilities{}
	if c.dataplane != nil {
		if got, err := c.dataplane.Capabilities(ctx); err == nil {
			caps = got
		}
	}
	compiled, diags := policy.Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			return policy.Compiled{}, fmt.Errorf("%w: %s: %s", ErrInvalidPolicy, d.Code, d.Message)
		}
	}
	return compiled, nil
}

func autoratePolicy(mode autorate.Mode, cfg policy.AutorateConfig) autorate.Policy {
	ap := autorate.Policy{
		Mode:        mode,
		MinBps:      cfg.MinBps,
		MaxBps:      cfg.MaxBps,
		InitialBps:  cfg.InitialBps,
		Target:      cfg.Target,
		Interval:    cfg.Interval,
		RespectPeak: cfg.RespectPeak,
	}
	defaults := autorate.DefaultPolicy(mode)
	if ap.MinBps == 0 {
		ap.MinBps = defaults.MinBps
	}
	if ap.MaxBps == 0 {
		ap.MaxBps = defaults.MaxBps
	}
	return ap
}

// syncAutoratePolicies 把编译结果同步到纯状态机，并写入初始 autorate 状态。
func (c *Controller) syncAutoratePolicies(ctx context.Context, doc policy.Document, compiled policy.Compiled, now time.Time) {
	for _, l := range doc.Links {
		link := l.Link
		cfg, ok := compiled.Autorate[link]
		if !ok {
			continue
		}
		cl, ok := compiled.Links[link]
		if !ok {
			continue
		}
		mode := autorate.Mode(cfg.Mode)
		c.arMu.Lock()
		if ov, ok := c.arOverrides[link]; ok {
			mode = ov
		}
		c.arMu.Unlock()
		c.ar.SetPolicy(link, autoratePolicy(mode, cfg))
		if st, err := c.saveAutorateState(ctx, link, mode, cfg, cl, nil, now); err == nil {
			c.recordAutorateMetric(link, st)
		}
	}
}

// saveAutorateState 持久化单链路 autorate 状态；若已有运行中状态则以其为准。
func (c *Controller) saveAutorateState(
	ctx context.Context,
	link string,
	mode autorate.Mode,
	cfg policy.AutorateConfig,
	cl policy.CompiledLink,
	sample *autorate.Sample,
	now time.Time,
) (store.AutorateState, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var out store.AutorateState
	existing, hasExisting := c.findAutorateState(ctx, link)
	if hasExisting {
		out = existing
	}
	out.LinkID = link
	out.Mode = string(mode)
	out.UpdatedAt = now
	defaults := autorate.DefaultPolicy(mode)
	out.MinBps = cfg.MinBps
	if out.MinBps == 0 {
		out.MinBps = defaults.MinBps
	}
	out.MaxBps = cfg.MaxBps
	if out.MaxBps == 0 {
		out.MaxBps = defaults.MaxBps
	}
	out.TargetNS = int64(cfg.Target)
	out.IntervalNS = int64(cfg.Interval)
	if out.TargetNS == 0 {
		out.TargetNS = int64(autorate.DefaultTarget)
	}
	if out.IntervalNS == 0 {
		out.IntervalNS = int64(autorate.DefaultInterval)
	}
	if out.LastChange.IsZero() {
		out.LastChange = now
	}
	modeChanged := !hasExisting || existing.Mode != string(mode)
	if modeChanged {
		out.LastChange = now
	}

	if arState, ok := c.ar.State(link); ok && mode != autorate.ModeOff {
		out.State = string(arState.State)
		out.RateBps = arState.RateBps
		out.PeakBps = arState.PeakBps
		if arState.Target > 0 {
			out.TargetNS = int64(arState.Target)
		}
		if arState.Interval > 0 {
			out.IntervalNS = int64(arState.Interval)
		}
		if !arState.LastChange.IsZero() {
			out.LastChange = arState.LastChange
		}
	} else if mode == autorate.ModeOff {
		out.State = "off"
		if out.RateBps == 0 {
			out.RateBps = cl.Tuncake.RateBits
		}
	} else {
		if out.State == "" || out.State == "off" || modeChanged {
			out.State = string(autorate.StateInit)
		}
		if out.RateBps == 0 {
			switch {
			case cl.Tuncake.RateBits > 0:
				out.RateBps = cl.Tuncake.RateBits
			case cfg.InitialBps > 0:
				out.RateBps = cfg.InitialBps
			default:
				out.RateBps = out.MaxBps / 2
			}
		}
	}
	if mode == autorate.ModeOff {
		out.State = "off"
		if hasExisting && existing.RateBps > 0 {
			out.RateBps = existing.RateBps
		}
	}
	if sample != nil {
		base := sample.BaseDelay
		if base <= 0 {
			base = sample.E2EBase
		}
		if base > 0 {
			out.BaseDelayNS = int64(base)
		}
		peak := sample.PeakDelay
		if sample.E2EBase > 0 {
			if e := sample.E2EPeak - sample.E2EBase; e > peak {
				peak = e
			}
		}
		if peak > 0 {
			out.PeakDelayNS = int64(peak)
		}
	}
	if out.RateBps == 0 && mode != autorate.ModeOff {
		switch {
		case cfg.InitialBps > 0:
			out.RateBps = cfg.InitialBps
		case out.MaxBps > 0:
			out.RateBps = out.MaxBps / 2
		}
	}
	if err := c.store.SaveAutorate(ctx, out); err != nil {
		return store.AutorateState{}, err
	}
	return out, nil
}

func (c *Controller) findAutorateState(ctx context.Context, link string) (store.AutorateState, bool) {
	list, err := c.store.ListAutorate(ctx)
	if err != nil {
		return store.AutorateState{}, false
	}
	for _, st := range list {
		if st.LinkID == link {
			return st, true
		}
	}
	return store.AutorateState{}, false
}

// TickAutorate 手工推进一个 autorate tick；供测试与回放使用。
func (c *Controller) TickAutorate(ctx context.Context) (int, error) {
	return c.stepAutorate(ctx)
}

// stepAutorate 对当前 active policy 的每个非 off 链路执行一个 tick。
// 决策通过 dataplane.Apply 以当前 generation 做 rate-only 热更（tun-cake）；
// 数据面拒绝时记录失败并触发连续 5 次 fail-safe。
func (c *Controller) stepAutorate(ctx context.Context) (int, error) {
	if c.dataplane == nil || c.store == nil {
		return 0, nil
	}
	active, err := c.store.Active(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if active.PolicyID == "" || active.Revision <= 0 {
		return 0, nil
	}
	doc, err := c.store.GetRevision(ctx, active.PolicyID, active.Revision)
	if err != nil {
		return 0, err
	}
	caps, err := c.dataplane.Capabilities(ctx)
	if err != nil {
		return 0, err
	}
	compiled, diags := policy.Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			return 0, fmt.Errorf("%w: %s: %s", ErrInvalidPolicy, d.Code, d.Message)
		}
	}
	snap, err := c.dataplane.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	processed := 0
	var errs []error
	for _, l := range doc.Links {
		link := l.Link
		cfg, ok := compiled.Autorate[link]
		if !ok {
			continue
		}
		cl, ok := compiled.Links[link]
		if !ok {
			continue
		}
		mode := autorate.Mode(cfg.Mode)
		c.arMu.Lock()
		if ov, ok := c.arOverrides[link]; ok {
			mode = ov
		}
		c.arMu.Unlock()
		if mode == autorate.ModeOff || mode == "" {
			continue
		}
		if c.dataplane.Name() != "tuncake" {
			err := fmt.Errorf("%w: autorate requires tun-cake dataplane, got %q", dataplane.ErrUnsupported, c.dataplane.Name())
			c.appendAutorateEvent(ctx, now, "warn", "autorate.unsupported",
				fmt.Sprintf("link %s autorate unsupported: %v", link, err), link,
				map[string]any{"mode": string(mode), "error": err.Error()})
			errs = append(errs, fmt.Errorf("control: autorate %s: %w", link, err))
			continue
		}
		if c.autorateIngressUnsupported(caps, mode) {
			err := fmt.Errorf("%w: dataplane capabilities lack autorate-ingress for mode %s", dataplane.ErrUnsupported, mode)
			c.appendAutorateEvent(ctx, now, "warn", "autorate.unsupported",
				fmt.Sprintf("link %s autorate unsupported: %v", link, err), link,
				map[string]any{"mode": string(mode), "error": err.Error()})
			errs = append(errs, fmt.Errorf("control: autorate %s: %w", link, err))
			continue
		}
		c.ar.SetPolicy(link, autoratePolicy(mode, cfg))
		ls, ok := snap.Links[link]
		if !ok {
			continue
		}
		sample := c.sampleFromSnapshot(snap, now, link, cl, ls)
		dec := c.ar.Tick(sample)
		processed++

		var applyErr error
		if !dec.NoChange && !dec.Disabled && dec.RateBps > 0 {
			req := c.autorateApplyRequest(active, doc.ID, l, cl, dec, mode, now)
			res, err := c.dataplane.Apply(ctx, req)
			if err == nil && !res.Accepted {
				err = fmt.Errorf("%w: dataplane rejected autorate rate %d", dataplane.ErrRejected, dec.RateBps)
			}
			if err != nil {
				applyErr = err
				disabled := c.ar.RecordApplyFailure(link)
				msg := fmt.Sprintf("link %s autorate apply failed: %v", link, err)
				detail := map[string]any{
					"rate_bps": dec.RateBps, "error": err.Error(), "disabled": disabled,
				}
				c.appendAutorateEvent(ctx, now, "warn", "autorate.apply_failed", msg, link, detail)
				if disabled {
					c.appendAutorateEvent(ctx, now, "error", "autorate.disabled",
						fmt.Sprintf("link %s autorate disabled after %d consecutive apply failures", link, autorate.MaxApplyFailures),
						link, detail)
				}
				errs = append(errs, fmt.Errorf("control: autorate apply %s: %w", link, err))
			} else {
				c.ar.RecordApplySuccess(link)
				c.updateLastGoodConfig(c.dataplane.Name(), req.Config)
			}
		}

		if st, err := c.saveAutorateState(ctx, link, mode, cfg, cl, &sample, now); err != nil {
			errs = append(errs, err)
		} else {
			c.recordAutorateMetric(link, st)
		}
		c.appendAutorateSample(ctx, now, link, sample)
		c.recordAutorateChange(ctx, now, link, mode, &sample, dec, applyErr != nil)
	}
	return processed, errors.Join(errs...)
}

func (c *Controller) autorateIngressUnsupported(caps apiv1.Capabilities, mode autorate.Mode) bool {
	if mode != autorate.ModeCakeIngress && mode != autorate.ModeHybrid {
		return false
	}
	// 能力列表为空表示旧数据面/测试替身未声明；不凭空拒绝 rate-only 应用。
	if len(caps.Features) == 0 {
		return false
	}
	return !caps.HasFeature("autorate-ingress")
}

func (c *Controller) sampleFromSnapshot(
	snap dataplane.Snapshot,
	now time.Time,
	link string,
	cl policy.CompiledLink,
	ls dataplane.LinkStats,
) autorate.Sample {
	current := ls.RateBps
	if current == 0 {
		current = cl.Tuncake.RateBits
	}
	s := autorate.Sample{
		Link:           link,
		At:             now,
		CurrentRateBps: current,
		BaseDelay:      time.Duration(ls.BaseDelayNS),
		PeakDelay:      time.Duration(ls.PeakDelayNS),
		AvgDelay:       time.Duration(ls.AvgDelayNS),
		Packets:        ls.Packets,
		Drops:          ls.Drops,
		ECNMarks:       ls.ECNMarks,
		BacklogBytes:   ls.BacklogBytes,
	}
	if snap.Capacity != nil {
		cap := snap.Capacity
		s.HasCapacity = true
		if s.PeakBps == 0 {
			s.PeakBps = cap.EstimatedPeakBps
		}
		s.Capacity = autorate.CapacitySample{
			Seq:                 cap.Seq,
			At:                  cap.At,
			WindowBytes:         cap.WindowBytes,
			WindowDurationNS:    cap.WindowDurationNS,
			PacketIntervalNS:    cap.PacketIntervalNS,
			AvgPacketIntervalNS: cap.AvgPacketIntervalNS,
			EstimatedPeakBps:    cap.EstimatedPeakBps,
			WindowsClosed:       cap.WindowsClosed,
			LastWindowAt:        cap.LastWindowAt,
		}
	}
	return s
}

func (c *Controller) autorateApplyRequest(
	active store.ActiveState,
	policyID string,
	link apiv1.LinkPolicy,
	cl policy.CompiledLink,
	dec autorate.Decision,
	mode autorate.Mode,
	now time.Time,
) dataplane.ApplyRequest {
	gen := active.Generation
	if st := c.reconciler.Status(); st.Generation > gen {
		gen = st.Generation
	}
	if gen == 0 {
		gen = 1
	}
	targetNS := cl.Tuncake.TargetNS
	if dec.Target > 0 {
		targetNS = int64(dec.Target)
	}
	intervalNS := cl.Tuncake.IntervalNS
	if dec.Interval > 0 {
		intervalNS = int64(dec.Interval)
	}
	ingress := mode == autorate.ModeCakeIngress || mode == autorate.ModeHybrid
	tc := &dataplane.TuncakeConfig{
		RateBits:        dec.RateBps,
		TargetNS:        targetNS,
		IntervalNS:      intervalNS,
		TinMode:         cl.Tuncake.TinMode,
		FlowMode:        cl.Tuncake.FlowMode,
		ECN:             cl.Tuncake.ECN,
		Wash:            cl.Tuncake.Wash,
		Overhead:        cl.Tuncake.Overhead,
		MPU:             cl.Tuncake.MPU,
		ACKFilter:       cl.Tuncake.ACKFilter,
		Limit:           cl.Tuncake.Limit,
		AutorateIngress: &ingress,
	}
	c.arMu.Lock()
	c.arSeq++
	seq := c.arSeq
	c.arMu.Unlock()
	return dataplane.ApplyRequest{
		Generation:         gen,
		ExpectedGeneration: 0,
		IdempotencyKey:     fmt.Sprintf("autorate:%s:%d:%d:%d", link.Link, gen, now.UnixNano(), seq),
		Config: dataplane.Config{
			Link:      link.Link,
			Direction: string(link.Direction),
			Tuncake:   tc,
		},
	}
}

func (c *Controller) appendAutorateSample(ctx context.Context, now time.Time, link string, sample autorate.Sample) {
	rate := sample.CurrentRateBps
	state := ""
	if st, ok := c.ar.State(link); ok {
		rate = st.RateBps
		state = string(st.State)
	}
	_ = c.store.AppendSample(ctx, store.Sample{
		LinkID:       link,
		At:           now,
		RateBps:      rate,
		PeakBps:      sample.PeakBps,
		BaseDelayNS:  int64(sample.BaseDelay),
		PeakDelayNS:  int64(sample.PeakDelay),
		Drops:        sample.Drops,
		ECNMarks:     sample.ECNMarks,
		BacklogBytes: sample.BacklogBytes,
		State:        state,
	})
}

func (c *Controller) recordAutorateChange(
	ctx context.Context,
	now time.Time,
	link string,
	mode autorate.Mode,
	sample *autorate.Sample,
	dec autorate.Decision,
	applyFailed bool,
) {
	st, ok := c.ar.State(link)
	if !ok {
		return
	}
	cur := arLastState{State: string(st.State), RateBps: st.RateBps, Disabled: st.Disabled}
	c.arMu.Lock()
	prev, hadPrev := c.arLast[link]
	c.arLast[link] = cur
	c.arMu.Unlock()
	if hadPrev && prev.RateBps != cur.RateBps && c.telemetry != nil {
		c.telemetry.RecordAutorateChange(link, cur.RateBps > prev.RateBps)
	}
	if hadPrev && prev == cur {
		return
	}
	if applyFailed && cur.Disabled {
		// disabled 事件已经由失败路径写入。
		return
	}
	msg := fmt.Sprintf("link %s autorate %s rate=%d", link, cur.State, cur.RateBps)
	c.appendAutorateEvent(ctx, now, "info", "autorate.state", msg, link, map[string]any{
		"mode": string(mode), "state": cur.State, "rate_bps": cur.RateBps,
		"reason": dec.Reason, "disabled": cur.Disabled,
	})
}

func (c *Controller) appendAutorateEvent(
	ctx context.Context,
	now time.Time,
	severity, code, message, link string,
	detail map[string]any,
) {
	data, _ := json.Marshal(detail)
	_ = c.store.AppendEvent(ctx, store.Event{
		At: now, Severity: severity, Code: code, Message: message,
		LinkID: link, DetailJSON: string(data),
	})
	c.events.Publish(event.Event{At: now, Kind: code, Severity: severity, Link: link, Message: message})
}

func (c *Controller) publishEvent(code, link, severity, message string) {
	c.events.Publish(event.Event{Kind: code, Severity: severity, Link: link, Message: message})
}

// ActivatePolicy 编译指定 revision、产生 generation 并同步 apply 到数据面。
//
// 编译发生在 store.Activate 之前，避免把无效文档变成 desired。apply 失败时
// reconciler 负责逆序回滚并持久化 degraded/failed；调用方不应自行重试同一
// generation。
func (c *Controller) ActivatePolicy(ctx context.Context, id string, rev int64) (apiv1.ApplyResult, error) {
	if id == "" {
		return apiv1.ApplyResult{}, errors.New("control: policy id is required")
	}
	if _, err := c.store.GetPolicy(ctx, id); err != nil {
		return apiv1.ApplyResult{}, err
	}
	if rev <= 0 {
		rec, err := c.store.GetPolicy(ctx, id)
		if err != nil {
			return apiv1.ApplyResult{}, err
		}
		rev = rec.LatestRevision
	}
	doc, err := c.store.GetRevision(ctx, id, rev)
	if err != nil {
		return apiv1.ApplyResult{}, err
	}
	caps := apiv1.Capabilities{}
	if c.dataplane != nil {
		caps, err = c.dataplane.Capabilities(ctx)
		if err != nil {
			return apiv1.ApplyResult{}, fmt.Errorf("control: capabilities: %w", err)
		}
	}
	compiled, diags := policy.Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			return apiv1.ApplyResult{
				APIVersion: apiv1.APIVersion, ID: id, Revision: rev, Diagnostics: diags,
			}, ErrInvalidPolicy
		}
	}

	gen, err := c.store.Activate(ctx, id, rev, "api")
	if err != nil {
		return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, ID: id, Revision: rev}, err
	}
	active, err := c.store.Active(ctx)
	if err != nil {
		return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, ID: id, Revision: rev}, err
	}
	c.setProgram(compiled.Program)
	c.syncObservability()
	c.syncAutoratePolicies(ctx, doc, compiled, c.clock.Now())
	out := apiv1.ApplyResult{
		APIVersion: apiv1.APIVersion,
		ID:         id,
		Revision:   rev,
		// desired_hash 与 store 记录一致，MarkApplied 后 applied_hash 可直接比对。
		Hash:        active.DesiredHash,
		Generation:  uint64(gen),
		Status:      string(store.StatusPending),
		Diagnostics: diags,
	}
	if c.dataplane == nil {
		out.Warnings = append(out.Warnings, "no dataplane configured; activation recorded but not applied")
		return out, nil
	}
	if len(compiled.Program.Rules) > 0 &&
		!caps.HasFeature("flow-rules") && !caps.HasFeature("rules") {
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"dataplane %q does not advertise flow-rules; %d compiled rule(s) remain control-plane only and are not enforced on traffic",
			c.dataplane.Name(), len(compiled.Program.Rules)))
	}

	plan := c.buildPlan(uint64(gen), out.Hash, id, rev, doc, compiled, caps, "policy")
	if err := c.reconciler.Apply(ctx, plan); err != nil {
		c.syncObservability()
		st := c.reconciler.Status()
		out.Status = string(st.State)
		out.AppliedGeneration = st.AppliedGeneration
		out.RequiresRestart = st.RequiresRestart
		return out, err
	}
	c.syncObservability()
	st := c.reconciler.Status()
	out.Status = string(st.State)
	out.AppliedGeneration = st.AppliedGeneration
	out.RequiresRestart = st.RequiresRestart
	return out, nil
}

// buildPlan 把编译结果转换为按链路顺序下发的 reconcile 计划。
// prefix 区分新激活（policy）与启动/降级对账（reconcile）的幂等键。
func (c *Controller) buildPlan(
	generation uint64,
	hash string,
	id string,
	rev int64,
	doc policy.Document,
	compiled policy.Compiled,
	caps apiv1.Capabilities,
	prefix string,
) reconcile.Plan {
	plan := reconcile.Plan{Generation: generation, Hash: hash}
	firstCall := true
	for _, link := range doc.Links {
		cl, ok := compiled.Links[link.Link]
		if !ok {
			continue
		}
		expected := uint64(0)
		if firstCall {
			expected = caps.Generation
			firstCall = false
		}
		req := dataplane.ApplyRequest{
			Generation:         generation,
			ExpectedGeneration: expected,
			IdempotencyKey:     fmt.Sprintf("%s:%s:rev%d:gen%d:%s", prefix, id, rev, generation, link.Link),
			Config:             dataplane.Config{Link: link.Link, Direction: string(link.Direction)},
		}
		if c.dataplane != nil && c.dataplane.Name() == "fwdstack" {
			req.Config.Fwdstack = &dataplane.FwdstackConfig{
				QueueKind:  cl.Fwdstack.QueueKind,
				QueueLimit: cl.Fwdstack.QueueLimit,
				Raw:        cl.Fwdstack.Raw,
			}
		} else {
			req.Config.Tuncake = &dataplane.TuncakeConfig{
				RateBits:        cl.Tuncake.RateBits,
				TargetNS:        cl.Tuncake.TargetNS,
				IntervalNS:      cl.Tuncake.IntervalNS,
				TinMode:         cl.Tuncake.TinMode,
				FlowMode:        cl.Tuncake.FlowMode,
				ECN:             cl.Tuncake.ECN,
				Wash:            cl.Tuncake.Wash,
				Overhead:        cl.Tuncake.Overhead,
				MPU:             cl.Tuncake.MPU,
				ACKFilter:       cl.Tuncake.ACKFilter,
				Limit:           cl.Tuncake.Limit,
				AutorateIngress: cl.Tuncake.AutorateIngress,
			}
		}
		plan.Calls = append(plan.Calls, reconcile.Call{Plane: c.dataplane, Request: req})
	}
	return plan
}

func (c *Controller) setProgram(p *rules.Program) {
	c.rulesMu.Lock()
	if c.program != nil {
		c.ownerMissBase += c.program.OwnerMissCount()
	}
	c.program = p
	c.rulesMu.Unlock()
	c.syncObservability()
}

// ObserveDNS 把 DNS 应答写入当前 active 规则程序的 domain→IP 表。
// 没有 active 程序时返回 false；映射变化会推进 RulesEpoch。
func (c *Controller) ObserveDNS(qname string, addrs []netip.Addr, ttl time.Duration) bool {
	c.rulesMu.RLock()
	p := c.program
	c.rulesMu.RUnlock()
	if p == nil {
		return false
	}
	p.Observe(qname, addrs, ttl)
	c.syncObservability()
	return true
}

// RulesEpoch 返回当前规则程序 + DNS 映射 epoch；尚无程序时为 0。
func (c *Controller) RulesEpoch() uint64 {
	c.rulesMu.RLock()
	p := c.program
	c.rulesMu.RUnlock()
	if p == nil {
		return 0
	}
	return p.RulesEpoch()
}

// RuleMissCounts 返回当前程序累计的 owner_miss / dns_miss。
func (c *Controller) RuleMissCounts() (ownerMiss, dnsMiss uint64) {
	c.rulesMu.RLock()
	p := c.program
	c.rulesMu.RUnlock()
	if p == nil {
		return 0, 0
	}
	st := p.Stats()
	return st.OwnerMiss, st.DNSMiss
}

// RollbackPolicy 激活当前 active revision 之前最近的 revision。
func (c *Controller) RollbackPolicy(ctx context.Context, id string) (apiv1.ApplyResult, error) {
	active, err := c.store.Active(ctx)
	if err != nil {
		return apiv1.ApplyResult{}, err
	}
	if active.PolicyID != id {
		return apiv1.ApplyResult{}, fmt.Errorf("control: active policy is %q, not %q", active.PolicyID, id)
	}
	revs, err := c.store.ListRevisions(ctx, id)
	if err != nil {
		return apiv1.ApplyResult{}, err
	}
	for _, rev := range revs {
		if rev.Revision < active.Revision {
			return c.ActivatePolicy(ctx, id, rev.Revision)
		}
	}
	return apiv1.ApplyResult{}, fmt.Errorf("control: policy %q has no earlier revision", id)
}
