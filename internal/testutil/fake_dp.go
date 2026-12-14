package testutil

import (
	"context"
	"errors"
	"sync"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
)

// FakeDataPlane 是可编程的数据面替身。
type FakeDataPlane struct {
	mu        sync.Mutex
	name      string
	caps      apiv1.Capabilities
	applyFunc func(context.Context, dataplane.ApplyRequest) (dataplane.ApplyResult, error)
	applyErr  error
	snapshot  dataplane.Snapshot
	applied   []dataplane.ApplyRequest
	closed    bool
}

// FakeOption 配置 FakeDataPlane。
type FakeOption func(*FakeDataPlane)

// WithCapabilities 设置能力摘要。
func WithCapabilities(c apiv1.Capabilities) FakeOption {
	return func(f *FakeDataPlane) { f.caps = c }
}

// WithApplyFunc 注入 Apply 行为（失败/超时/拒绝）。
func WithApplyFunc(fn func(context.Context, dataplane.ApplyRequest) (dataplane.ApplyResult, error)) FakeOption {
	return func(f *FakeDataPlane) { f.applyFunc = fn }
}

// WithSnapshot 设置固定快照。
func WithSnapshot(s dataplane.Snapshot) FakeOption {
	return func(f *FakeDataPlane) { f.snapshot = s }
}

// NewFakeDataPlane 创建替身；默认接受所有 apply 并记录代际。
func NewFakeDataPlane(name string, opts ...FakeOption) *FakeDataPlane {
	f := &FakeDataPlane{
		name: name,
		caps: apiv1.Capabilities{Name: name, Version: "test", Proto: 1, Tins: 4},
		snapshot: dataplane.Snapshot{
			Name:   name,
			At:     time.Unix(0, 0).UTC(),
			Health: dataplane.HealthHealthy,
			Links:  map[string]dataplane.LinkStats{},
		},
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// Name 实现 dataplane.DataPlane。
func (f *FakeDataPlane) Name() string { return f.name }

// Capabilities 实现 dataplane.DataPlane。
func (f *FakeDataPlane) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	_ = ctx
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.caps, nil
}

// Apply 实现 dataplane.DataPlane。
func (f *FakeDataPlane) Apply(ctx context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return dataplane.ApplyResult{}, errors.New("testutil: closed")
	}
	fn := f.applyFunc
	applyErr := f.applyErr
	f.mu.Unlock()

	if applyErr != nil {
		return dataplane.ApplyResult{}, applyErr
	}
	if fn != nil {
		res, err := fn(ctx, req)
		if err != nil {
			return res, err
		}
		f.mu.Lock()
		f.applied = append(f.applied, req)
		f.mu.Unlock()
		return res, nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, req)
	f.snapshot.Generation = req.Generation
	return dataplane.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
}

// Snapshot 实现 dataplane.DataPlane。
func (f *FakeDataPlane) Snapshot(ctx context.Context) (dataplane.Snapshot, error) {
	_ = ctx
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot, nil
}

// Subscribe 默认不支持，调用方应退回轮询。
func (f *FakeDataPlane) Subscribe(ctx context.Context) (<-chan dataplane.Event, error) {
	_ = ctx
	return nil, dataplane.ErrUnsupported
}

// Close 实现 dataplane.DataPlane。
func (f *FakeDataPlane) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// SetApplyError 让后续 Apply 返回固定错误；nil 清除。
func (f *FakeDataPlane) SetApplyError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyErr = err
}

// Applied 返回已接受的 apply 请求副本。
func (f *FakeDataPlane) Applied() []dataplane.ApplyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]dataplane.ApplyRequest, len(f.applied))
	copy(out, f.applied)
	return out
}
