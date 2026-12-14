package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/policy"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/store"
)

// ErrInvalidPolicy 表示策略 JSON 未通过解码/校验。
var ErrInvalidPolicy = errors.New("control: invalid policy")

// Options 是公共库初始化参数。
type Options struct {
	DBPath    string
	DataPlane dataplane.DataPlane // 进程内实现；nil 时仅管理策略
	Autorate  bool
}

// Controller 是嵌入式控制面。
type Controller struct {
	clock      clock.Clock
	store      store.Store
	dataplane  dataplane.DataPlane
	reconciler *reconcile.Reconciler
	events     *event.Bus
	autorate   bool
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
	bus := event.NewBus()
	return &Controller{
		clock:      clock.New(),
		store:      st,
		dataplane:  opts.DataPlane,
		reconciler: reconcile.New(clock.New(), dps, st, bus),
		events:     bus,
		autorate:   opts.Autorate,
	}, nil
}

// Start 启动后台任务；W-11 的 apply 由 ActivatePolicy 同步驱动。
// TODO(W-12/W-14): telemetry 与 autorate tick。
func (c *Controller) Start(ctx context.Context) error { _ = ctx; return nil }

// Close 按“先停写、再停后台、最后关闭数据面/DB”的顺序关闭。
func (c *Controller) Close(ctx context.Context) error {
	_ = ctx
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

// SetAutorate 切换单链路 autorate 模式。
// TODO(W-12): 更新编译结果并唤醒 reconcile；当前显式未实现。
func (c *Controller) SetAutorate(link string, mode string) error {
	if link == "" {
		return errors.New("control: link is required")
	}
	switch autorate.Mode(mode) {
	case autorate.ModeOff, autorate.ModeCakeIngress, autorate.ModeCoDel, autorate.ModeHybrid:
		return errors.New("control: W-12 autorate switching not implemented")
	default:
		return fmt.Errorf("control: unknown autorate mode %q", mode)
	}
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
