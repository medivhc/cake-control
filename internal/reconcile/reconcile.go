package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

// ErrNoDataPlane 表示没有可用数据面。
var ErrNoDataPlane = errors.New("reconcile: no dataplane")

// ErrInvalidPlan 表示调用方提交的 apply 计划不满足代际/幂等约束。
var ErrInvalidPlan = errors.New("reconcile: invalid plan")

// Status 是 reconcile 对外可见的 applied 状态。
type Status struct {
	Generation        uint64
	AppliedGeneration uint64
	State             store.Status
	LastError         string
	RequiresRestart   bool
}

// Call 是一次数据面 apply；Plane 必须非 nil。
type Call struct {
	Plane   dataplane.DataPlane
	Request dataplane.ApplyRequest
}

// Plan 是一代配置在数据面上的有序 apply 集合。
// 调用方负责把 fwdstack 排在 tun-cake 之前。
type Plan struct {
	Generation uint64
	Hash       string
	Calls      []Call
}

// Metrics 接收数据面 apply 次数/结果与耗时（由控制面 telemetry 实现）。
type Metrics interface {
	RecordApply(name string, d time.Duration, result string)
}

// Reconciler 是 desired → applied 的唯一总装层。
type Reconciler struct {
	mu        sync.Mutex
	clock     clock.Clock
	metrics   Metrics
	onApplied func(Plan)

	applyMu sync.Mutex

	dataplanes []dataplane.DataPlane
	store      store.Store
	events     *event.Bus
	status     Status

	applyTimeout    time.Duration
	describeTimeout time.Duration
	retryBase       time.Duration
	retryMax        time.Duration
	maxAttempts     int

	// lastApplied[plane][link] 保存每个数据面上一次成功配置，用于逆序回滚。
	lastApplied map[string]map[string]dataplane.ApplyRequest
}

// New 创建 reconciler；store/events 可为 nil（嵌入式/单测）。
func New(c clock.Clock, dps []dataplane.DataPlane, st store.Store, bus *event.Bus) *Reconciler {
	if c == nil {
		c = clock.New()
	}
	return &Reconciler{
		clock:           c,
		dataplanes:      dps,
		store:           st,
		events:          bus,
		status:          Status{State: store.StatusPending},
		applyTimeout:    5 * time.Second,
		describeTimeout: 2 * time.Second,
		retryBase:       time.Second,
		retryMax:        30 * time.Second,
		maxAttempts:     3,
		lastApplied:     make(map[string]map[string]dataplane.ApplyRequest),
	}
}

// SetOnApplied 注入 apply 成功并持久化后的回调（control 用于写 last_good）。
func (r *Reconciler) SetOnApplied(fn func(Plan)) {
	r.mu.Lock()
	r.onApplied = fn
	r.mu.Unlock()
}

// SetDegradedReadonly 标记当前进程处于 last_good 只读降级状态。
func (r *Reconciler) SetDegradedReadonly(msg string) {
	r.mu.Lock()
	r.status.State = store.StatusDegradedReadonly
	r.status.LastError = msg
	r.mu.Unlock()
}

// SetMetrics 注入可选指标记录器；nil 关闭记录。
func (r *Reconciler) SetMetrics(m Metrics) {
	r.mu.Lock()
	r.metrics = m
	r.mu.Unlock()
}

func (r *Reconciler) recordApply(name string, d time.Duration, result string) {
	r.mu.Lock()
	m := r.metrics
	r.mu.Unlock()
	if m != nil {
		m.RecordApply(name, d, result)
	}
}

func applyResultLabel(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, dataplane.ErrRejected), errors.Is(err, ErrInvalidPlan):
		return "rejected"
	case errors.Is(err, dataplane.ErrConflict):
		return "conflict"
	case errors.Is(err, dataplane.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		return "unavailable"
	case errors.Is(err, dataplane.ErrRequiresRestart):
		return "requires_restart"
	default:
		return "error"
	}
}

// SetTimeouts 调整 apply 与 describe 对账超时；<=0 使用默认值。
func (r *Reconciler) SetTimeouts(apply, describe time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if apply > 0 {
		r.applyTimeout = apply
	}
	if describe > 0 {
		r.describeTimeout = describe
	}
}

// SetRetry 调整可重试错误的退避参数（测试可注入毫秒级）。
func (r *Reconciler) SetRetry(base, max time.Duration, attempts int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if base > 0 {
		r.retryBase = base
	}
	if max > 0 {
		r.retryMax = max
	}
	if attempts > 0 {
		r.maxAttempts = attempts
	}
}

// RetryDelay 返回第 attempt 次失败后的退避：1s→2s→4s→…→30s。
func RetryDelay(base, max time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if max <= 0 {
		max = 30 * time.Second
	}
	d := base
	for i := 0; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// Status 返回当前状态副本。
func (r *Reconciler) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// ApplyOnce 按给定顺序串行应用一组请求，兼容 W-02 调用方。
func (r *Reconciler) ApplyOnce(ctx context.Context, generation uint64, reqs []dataplane.ApplyRequest) error {
	if len(r.dataplanes) == 0 {
		return ErrNoDataPlane
	}
	if len(reqs) != len(r.dataplanes) {
		return fmt.Errorf("%w: got %d requests for %d dataplanes", ErrInvalidPlan, len(reqs), len(r.dataplanes))
	}
	calls := make([]Call, len(reqs))
	for i := range reqs {
		calls[i] = Call{Plane: r.dataplanes[i], Request: reqs[i]}
	}
	return r.Apply(ctx, Plan{Generation: generation, Calls: calls})
}

// Apply 串行应用一代配置。
//
// 语义：CAS/幂等由数据面执行；超时后用 Capabilities(describe) 对账；
// 任一失败按逆序回滚本代已成功的调用；回滚成功 → degraded，回滚失败 →
// failed。固定 apply 顺序由调用方提供（DESIGN §6.5）。
func (r *Reconciler) Apply(ctx context.Context, plan Plan) error {
	if len(plan.Calls) == 0 {
		return ErrNoDataPlane
	}
	if plan.Generation == 0 {
		return fmt.Errorf("%w: generation must be > 0", ErrInvalidPlan)
	}
	for i := range plan.Calls {
		c := &plan.Calls[i]
		if c.Plane == nil {
			return fmt.Errorf("%w: call %d has no dataplane", ErrInvalidPlan, i)
		}
		if c.Request.Generation != plan.Generation {
			return fmt.Errorf("%w: call %d generation %d != plan %d",
				ErrInvalidPlan, i, c.Request.Generation, plan.Generation)
		}
		if err := c.Request.Validate(); err != nil {
			return fmt.Errorf("%w: call %d: %v", ErrInvalidPlan, i, err)
		}
	}

	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.mu.Lock()
	r.status.Generation = plan.Generation
	r.status.State = store.StatusPending
	r.status.LastError = ""
	r.status.RequiresRestart = false
	r.mu.Unlock()

	succeeded := make([]Call, 0, len(plan.Calls))
	for _, call := range plan.Calls {
		start := r.clock.Now()
		res, err := r.applyCall(ctx, call)
		r.recordApply(call.Plane.Name(), nonNegative(r.clock.Since(start)), applyResultLabel(err))
		if err != nil {
			rbErr := r.rollback(plan.Generation, succeeded)
			r.fail(plan.Generation, call.Plane.Name(), err, rbErr)
			return errors.Join(err, rbErr)
		}
		succeeded = append(succeeded, call)
		if res.RequiresRestart {
			r.mu.Lock()
			r.status.RequiresRestart = true
			r.mu.Unlock()
		}
	}

	for _, call := range succeeded {
		r.rememberApplied(call)
	}

	r.mu.Lock()
	r.status.AppliedGeneration = plan.Generation
	if r.status.RequiresRestart {
		r.status.State = store.StatusPendingRestart
	} else {
		r.status.State = store.StatusApplied
	}
	state := r.status.State
	r.mu.Unlock()

	if err := r.persist(ctx, plan, state, ""); err != nil {
		r.mu.Lock()
		r.status.LastError = err.Error()
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	cb := r.onApplied
	r.mu.Unlock()
	if cb != nil {
		cb(plan)
	}
	r.publish("apply", plan.Generation, "")
	return nil
}

func (r *Reconciler) applyCall(ctx context.Context, call Call) (dataplane.ApplyResult, error) {
	var lastErr error
	r.mu.Lock()
	attempts := r.maxAttempts
	r.mu.Unlock()
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		res, err := r.applyOnce(ctx, call)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !isRetryable(err) {
			return res, err
		}
		if attempt == attempts-1 {
			break
		}
		r.mu.Lock()
		base, max := r.retryBase, r.retryMax
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return res, errors.Join(err, ctx.Err())
		case <-r.clock.After(RetryDelay(base, max, attempt)):
		}
	}
	return dataplane.ApplyResult{}, lastErr
}

func (r *Reconciler) applyOnce(ctx context.Context, call Call) (dataplane.ApplyResult, error) {
	r.mu.Lock()
	timeout := r.applyTimeout
	describeTimeout := r.describeTimeout
	r.mu.Unlock()

	applyCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		applyCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	res, err := call.Plane.Apply(applyCtx, call.Request)
	if err == nil {
		if !res.Accepted {
			return res, fmt.Errorf("%w: %s rejected the config", dataplane.ErrRejected, call.Plane.Name())
		}
		if res.AppliedGeneration != 0 && res.AppliedGeneration != call.Request.Generation {
			return res, fmt.Errorf("%w: %s applied generation %d, want %d",
				dataplane.ErrConflict, call.Plane.Name(), res.AppliedGeneration, call.Request.Generation)
		}
		return res, nil
	}
	if errors.Is(err, dataplane.ErrRequiresRestart) {
		res.Accepted = true
		res.RequiresRestart = true
		return res, nil
	}
	if !isTimeout(err) && !errors.Is(err, dataplane.ErrUnavailable) {
		return res, err
	}

	// 超时/不可用后必须 describe 对账，不能盲目重试导致重复应用。
	describeCtx, cancelDescribe := context.WithTimeout(context.Background(), describeTimeout)
	defer cancelDescribe()
	caps, capErr := call.Plane.Capabilities(describeCtx)
	if capErr != nil {
		return res, errors.Join(err, fmt.Errorf("describe: %w", capErr))
	}
	switch caps.Generation {
	case call.Request.Generation:
		return dataplane.ApplyResult{Accepted: true, AppliedGeneration: call.Request.Generation}, nil
	case call.Request.ExpectedGeneration, 0:
		return dataplane.ApplyResult{}, fmt.Errorf("%w: %s generation %d is not applied: %v",
			dataplane.ErrUnavailable, call.Plane.Name(), call.Request.Generation, err)
	default:
		return dataplane.ApplyResult{}, fmt.Errorf("%w: %s generation is %d, want %d or %d",
			dataplane.ErrConflict, call.Plane.Name(), caps.Generation,
			call.Request.ExpectedGeneration, call.Request.Generation)
	}
}

func (r *Reconciler) rollback(failedGeneration uint64, succeeded []Call) error {
	var errs []error
	for i := len(succeeded) - 1; i >= 0; i-- {
		call := succeeded[i]
		prev, ok := r.previous(call)
		if !ok {
			errs = append(errs, fmt.Errorf("rollback %s/%s: no previous applied config",
				call.Plane.Name(), call.Request.Config.Link))
			continue
		}
		// 每次失败代际使用独立幂等键，避免上一次失败的 rollback 结果被缓存命中。
		prev.IdempotencyKey = fmt.Sprintf("rollback:gen%d:%s", failedGeneration, prev.IdempotencyKey)
		start := r.clock.Now()
		_, err := r.applyOnce(context.Background(), Call{Plane: call.Plane, Request: prev})
		result := "rollback_ok"
		if err != nil {
			result = "rollback_failed"
			errs = append(errs, fmt.Errorf("rollback %s/%s: %w", call.Plane.Name(), prev.Config.Link, err))
		}
		r.recordApply(call.Plane.Name(), nonNegative(r.clock.Since(start)), result)
	}
	return errors.Join(errs...)
}

func nonNegative(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}

func (r *Reconciler) previous(call Call) (dataplane.ApplyRequest, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	byLink := r.lastApplied[call.Plane.Name()]
	if byLink == nil {
		return dataplane.ApplyRequest{}, false
	}
	prev, ok := byLink[call.Request.Config.Link]
	return prev, ok
}

func (r *Reconciler) rememberApplied(call Call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	byLink := r.lastApplied[call.Plane.Name()]
	if byLink == nil {
		byLink = make(map[string]dataplane.ApplyRequest)
		r.lastApplied[call.Plane.Name()] = byLink
	}
	byLink[call.Request.Config.Link] = call.Request
}

func (r *Reconciler) fail(gen uint64, plane string, applyErr, rollbackErr error) {
	state := store.StatusDegraded
	msg := applyErr.Error()
	if rollbackErr != nil {
		state = store.StatusFailed
		msg = applyErr.Error() + "; rollback failed: " + rollbackErr.Error()
	}
	r.mu.Lock()
	r.status.State = state
	r.status.LastError = msg
	r.mu.Unlock()
	if r.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if state == store.StatusFailed {
			_ = r.store.MarkFailed(ctx, gen, msg)
		} else {
			_ = r.store.MarkDegraded(ctx, gen, msg)
		}
	}
	r.publish("apply_failed", gen, plane+": "+msg)
}

func (r *Reconciler) persist(ctx context.Context, plan Plan, state store.Status, msg string) error {
	if r.store == nil {
		return nil
	}
	// 即使调用方断开连接，也要把已生效的代际写回，避免状态永久停在 pending。
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := r.store.MarkApplied(persistCtx, plan.Generation, plan.Hash, state, msg); err != nil {
		return fmt.Errorf("reconcile: persist applied generation: %w", err)
	}
	return nil
}

func (r *Reconciler) publish(kind string, gen uint64, msg string) {
	if r.events == nil {
		return
	}
	severity := "info"
	if kind == "apply_failed" {
		severity = "warn"
	}
	r.events.Publish(event.Event{At: r.clock.Now(), Kind: kind, Severity: severity, Generation: gen, Message: msg})
}

func isTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

func isRetryable(err error) bool {
	return errors.Is(err, dataplane.ErrUnavailable) || isTimeout(err)
}
