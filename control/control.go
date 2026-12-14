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
// TODO(W-10): last_good 降级启动；W-11: 启动 reconcile 循环。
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

// Start 启动后台任务。
// TODO(W-11/W-12): 启动 reconcile 循环、telemetry 与 autorate tick。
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

// ApplyPolicyJSON 校验并保存一份策略 revision。
//
// TODO(W-10): 调用 store.SaveRevision 并返回 revision/hash；是否激活由
// 独立方法完成（与 API 的 POST /policies 一致）。
func (c *Controller) ApplyPolicyJSON(doc []byte) (apiv1.ApplyResult, error) {
	parsed, err := apiv1.DecodeDocument(doc)
	if err != nil {
		return apiv1.ApplyResult{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	diags := policy.Validate(parsed, apiv1.Capabilities{})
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
