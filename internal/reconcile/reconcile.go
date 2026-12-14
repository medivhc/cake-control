package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

// ErrNoDataPlane 表示没有可用数据面。
var ErrNoDataPlane = errors.New("reconcile: no dataplane")

// Status 是 reconcile 对外可见的 applied 状态。
type Status struct {
	Generation        uint64
	AppliedGeneration uint64
	State             store.Status
	LastError         string
	RequiresRestart   bool
}

// Reconciler 是 desired → applied 的唯一总装层。
type Reconciler struct {
	mu         sync.Mutex
	clock      clock.Clock
	dataplanes []dataplane.DataPlane
	store      store.Store
	events     *event.Bus
	status     Status
}

// New 创建 reconciler；store/events 可为 nil（嵌入式/单测）。
func New(c clock.Clock, dps []dataplane.DataPlane, st store.Store, bus *event.Bus) *Reconciler {
	return &Reconciler{clock: c, dataplanes: dps, store: st, events: bus, status: Status{State: store.StatusPending}}
}

// Status 返回当前状态副本。
func (r *Reconciler) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// ApplyOnce 按给定顺序串行应用一组请求。
//
// 顺序由调用方保证（W-01 要求 fwdstack 先、tun-cake 后）。
// TODO(W-11): 单 goroutine 循环、CAS/幂等键、超时对账、逆序回滚、
// 1s→30s 退避与 degraded/failed 状态迁移。
func (r *Reconciler) ApplyOnce(ctx context.Context, generation uint64, reqs []dataplane.ApplyRequest) error {
	if len(r.dataplanes) == 0 {
		return ErrNoDataPlane
	}
	if len(reqs) != len(r.dataplanes) {
		return fmt.Errorf("reconcile: got %d requests for %d dataplanes", len(reqs), len(r.dataplanes))
	}
	r.mu.Lock()
	r.status.Generation = generation
	r.status.State = store.StatusPending
	r.mu.Unlock()

	for i, dp := range r.dataplanes {
		req := reqs[i]
		res, err := dp.Apply(ctx, req)
		if err != nil {
			r.fail(generation, fmt.Errorf("%s: %w", dp.Name(), err))
			return err
		}
		if !res.Accepted {
			err := fmt.Errorf("%s: apply rejected", dp.Name())
			r.fail(generation, err)
			return err
		}
		if res.RequiresRestart {
			r.mu.Lock()
			r.status.RequiresRestart = true
			r.status.State = store.StatusPendingRestart
			r.mu.Unlock()
		}
	}

	r.mu.Lock()
	r.status.AppliedGeneration = generation
	if !r.status.RequiresRestart {
		r.status.State = store.StatusApplied
	}
	r.mu.Unlock()

	if r.events != nil {
		r.events.Publish(event.Event{At: r.clock.Now(), Kind: "apply", Generation: generation})
	}
	return nil
}

func (r *Reconciler) fail(gen uint64, err error) {
	r.mu.Lock()
	r.status.State = store.StatusDegraded
	r.status.LastError = err.Error()
	r.mu.Unlock()
	if r.events != nil {
		r.events.Publish(event.Event{At: r.clock.Now(), Kind: "apply_failed", Generation: gen, Message: err.Error()})
	}
}
