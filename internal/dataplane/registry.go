package dataplane

import (
	"context"
	"errors"
	"fmt"
	"sync"

	public "github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
)

// ErrDuplicate 表示同名数据面已注册。
var ErrDuplicate = errors.New("dataplane: duplicate name")

// Registry 是命名数据面的内存注册表。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]public.DataPlane
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry { return &Registry{entries: make(map[string]public.DataPlane)} }

// Register 注册数据面；重名返回 ErrDuplicate。
func (r *Registry) Register(dp public.DataPlane) error {
	if dp == nil {
		return errors.New("dataplane: nil dataplane")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := dp.Name()
	if _, ok := r.entries[name]; ok {
		return fmt.Errorf("%w: %s", ErrDuplicate, name)
	}
	r.entries[name] = dp
	return nil
}

// Get 按名字查找。
func (r *Registry) Get(name string) (public.DataPlane, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	dp, ok := r.entries[name]
	return dp, ok
}

// List 返回注册的数据面（顺序不稳定）。
func (r *Registry) List() []public.DataPlane {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]public.DataPlane, 0, len(r.entries))
	for _, dp := range r.entries {
		out = append(out, dp)
	}
	return out
}

// Close 关闭全部数据面并汇总错误。
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for _, dp := range r.entries {
		if err := dp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	r.entries = make(map[string]public.DataPlane)
	return errors.Join(errs...)
}

// Supervisor 管理单个数据面的 hello/重连/健康状态。
// TODO(W-11): 指数退避重连、describe 对账、事件发布。
type Supervisor struct {
	dp    public.DataPlane
	clock clock.Clock

	mu    sync.RWMutex
	state public.SupervisorState
}

// NewSupervisor 创建监督器；Start 之前状态为离线。
func NewSupervisor(c clock.Clock, dp public.DataPlane) *Supervisor {
	name := ""
	if dp != nil {
		name = dp.Name()
	}
	return &Supervisor{dp: dp, clock: c, state: public.SupervisorState{Name: name}}
}

// Start 执行一次 hello 并记录能力。
// TODO(W-11): 后台重连循环与订阅。
func (s *Supervisor) Start(ctx context.Context) error {
	if s.dp == nil {
		return errors.New("dataplane: supervisor has no dataplane")
	}
	caps, err := s.dp.Capabilities(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.state.Up = false
		s.state.LastError = err.Error()
		return err
	}
	s.state.Up = true
	s.state.Generation = caps.Generation
	s.state.LastError = ""
	return nil
}

// Stop 标记离线；不主动关闭数据面进程。
func (s *Supervisor) Stop(ctx context.Context) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Up = false
	return nil
}

// State 返回监督状态。
func (s *Supervisor) State() public.SupervisorState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

// DataPlane 返回被监督的数据面。
func (s *Supervisor) DataPlane() public.DataPlane { return s.dp }
