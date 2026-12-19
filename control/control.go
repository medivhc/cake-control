package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/policy"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/rules"
	"github.com/medivhc/cake-control/internal/store"
)

// ErrInvalidPolicy 表示策略 JSON 未通过解码/校验。
var ErrInvalidPolicy = errors.New("control: invalid policy")

// ErrInvalidAutorateMode 表示 POST /v1/autorate 的 mode 不在允许枚举内。
var ErrInvalidAutorateMode = errors.New("control: invalid autorate mode")

// Options 是公共库初始化参数。
type Options struct {
	DBPath    string
	DataPlane dataplane.DataPlane // 进程内实现；nil 时仅管理策略
	// Autorate 为 true 时 Start 启动后台 autorate tick；默认 false。
	// 策略本身默认 autorate=off，只有显式开启模式后才改速率。
	Autorate bool
	// Clock 可选，测试注入 VirtualClock；nil 使用系统时钟。
	Clock clock.Clock
	// Tick 是后台 autorate tick 周期；<=0 使用 250ms。
	Tick time.Duration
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
	arWG     sync.WaitGroup

	rulesMu sync.RWMutex
	program *rules.Program
}

type arLastState struct {
	State    string
	RateBps  uint64
	Disabled bool
}

// New 打开数据库、迁移并装配 reconciler。
// TODO(W-14): last_good 降级启动与后台 reconcile 循环。
func New(opts Options) (*Controller, error) {
	if opts.DBPath == "" {
		return nil, errors.New("control: DBPath is required")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: opts.DBPath})
	if err != nil {
		return nil, err
	}
	if err := st.Migrate(ctx); err != nil {
		_ = st.Close()
		return nil, err
	}
	var dps []dataplane.DataPlane
	if opts.DataPlane != nil {
		dps = append(dps, opts.DataPlane)
	}
	clk := opts.Clock
	if clk == nil {
		clk = clock.New()
	}
	tick := opts.Tick
	if tick <= 0 {
		tick = autorate.DefaultTick
	}
	bus := event.NewBus()
	return &Controller{
		clock:       clk,
		store:       st,
		dataplane:   opts.DataPlane,
		reconciler:  reconcile.New(clk, dps, st, bus),
		events:      bus,
		autorate:    opts.Autorate,
		tick:        tick,
		ar:          autorate.New(clk, nil),
		arOverrides: make(map[string]autorate.Mode),
		arLast:      make(map[string]arLastState),
	}, nil
}

// Start 启动后台任务；W-11 的 apply 由 ActivatePolicy 同步驱动。
// Options.Autorate=true 时启动 autorate tick 循环；默认 off 不启动。
// TODO(W-14): telemetry 后台轮询。
func (c *Controller) Start(ctx context.Context) error {
	if !c.autorate || c.dataplane == nil {
		return nil
	}
	c.bgMu.Lock()
	if c.arCancel != nil {
		c.bgMu.Unlock()
		return nil
	}
	loopCtx, cancel := context.WithCancel(ctx)
	c.arCancel = cancel
	c.bgMu.Unlock()

	c.arWG.Add(1)
	go c.autorateLoop(loopCtx)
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

// Close 按“先停写、再停后台、最后关闭数据面/DB”的顺序关闭。
func (c *Controller) Close(ctx context.Context) error {
	_ = ctx
	c.stopAutorate()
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
	if _, err := c.saveAutorateState(ctx, link, m, cfg, cl, nil, now); err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"mode": string(m)})
	msg := fmt.Sprintf("link %s autorate mode set to %s", link, m)
	_ = c.store.AppendEvent(ctx, store.Event{
		At: now, Severity: "info", Code: "autorate.mode", Message: msg,
		LinkID: link, DetailJSON: string(detail),
	})
	c.events.Publish(event.Event{At: now, Kind: "autorate.mode", Link: link, Message: msg})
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
		_, _ = c.saveAutorateState(ctx, link, mode, cfg, cl, nil, now)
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
			}
		}

		if _, err := c.saveAutorateState(ctx, link, mode, cfg, cl, &sample, now); err != nil {
			errs = append(errs, err)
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
	c.events.Publish(event.Event{At: now, Kind: code, Link: link, Message: message})
}

func (c *Controller) publishEvent(code, link, severity, message string) {
	_ = severity
	c.events.Publish(event.Event{Kind: code, Link: link, Message: message})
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

	plan := reconcile.Plan{Generation: uint64(gen), Hash: out.Hash}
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
			Generation:         uint64(gen),
			ExpectedGeneration: expected,
			IdempotencyKey:     fmt.Sprintf("policy:%s:rev%d:gen%d:%s", id, rev, gen, link.Link),
			Config:             dataplane.Config{Link: link.Link, Direction: string(link.Direction)},
		}
		if c.dataplane.Name() == "fwdstack" {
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
	if err := c.reconciler.Apply(ctx, plan); err != nil {
		st := c.reconciler.Status()
		out.Status = string(st.State)
		out.AppliedGeneration = st.AppliedGeneration
		out.RequiresRestart = st.RequiresRestart
		return out, err
	}
	st := c.reconciler.Status()
	out.Status = string(st.State)
	out.AppliedGeneration = st.AppliedGeneration
	out.RequiresRestart = st.RequiresRestart
	return out, nil
}

func (c *Controller) setProgram(p *rules.Program) {
	c.rulesMu.Lock()
	c.program = p
	c.rulesMu.Unlock()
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
