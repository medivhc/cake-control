package dataplane

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
)

// ErrDuplicate 表示同名数据面已注册。
var ErrDuplicate = errors.New("dataplane: duplicate name")

// ErrNotFound 表示指定名字的数据面未注册。
var ErrNotFound = errors.New("dataplane: not found")

// Registry 是命名数据面的内存注册表。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]public.DataPlane
	bus     *event.Bus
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

// SetEventBus 注入事件总线；reconnect/hello 结果会发布到该总线。
func (r *Registry) SetEventBus(bus *event.Bus) {
	r.mu.Lock()
	r.bus = bus
	r.mu.Unlock()
}

// Reconnect 对指定数据面执行 hello/describe（Capabilities）对账。
func (r *Registry) Reconnect(ctx context.Context, name string) (apiv1.Capabilities, error) {
	r.mu.RLock()
	dp, ok := r.entries[name]
	bus := r.bus
	r.mu.RUnlock()
	if !ok {
		return apiv1.Capabilities{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	caps, err := dp.Capabilities(ctx)
	if bus != nil {
		if err != nil {
			bus.Publish(event.Event{Kind: "dataplane.reconnect_failed", Message: name + ": " + err.Error()})
		} else {
			bus.Publish(event.Event{Kind: "dataplane.reconnected", Generation: caps.Generation,
				Message: fmt.Sprintf("%s generation=%d", name, caps.Generation)})
		}
	}
	return caps, err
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
// Start 首次 hello 失败时按指数退避（1s→2s→…→30s）后台重连，并在
// Stop/ctx 取消时退出；成功/失败通过事件总线发布。
type Supervisor struct {
	dp    public.DataPlane
	clock clock.Clock

	mu    sync.RWMutex
	state public.SupervisorState

	bus      *event.Bus
	cancel   context.CancelFunc
	loopID   uint64
	wg       sync.WaitGroup
	retryMin time.Duration
	retryMax time.Duration
}

// NewSupervisor 创建监督器；Start 之前状态为离线。
func NewSupervisor(c clock.Clock, dp public.DataPlane) *Supervisor {
	if c == nil {
		c = clock.New()
	}
	name := ""
	if dp != nil {
		name = dp.Name()
	}
	return &Supervisor{
		dp: dp, clock: c, state: public.SupervisorState{Name: name},
		retryMin: time.Second, retryMax: 30 * time.Second,
	}
}

// SetEventBus 注入事件总线（可选）。
func (s *Supervisor) SetEventBus(bus *event.Bus) {
	s.mu.Lock()
	s.bus = bus
	s.mu.Unlock()
}

// Reconnect 同步执行一次 hello/describe 并更新健康状态。
func (s *Supervisor) Reconnect(ctx context.Context) error {
	if s.dp == nil {
		return errors.New("dataplane: supervisor has no dataplane")
	}
	caps, err := s.dp.Capabilities(ctx)
	s.mu.Lock()
	if err != nil {
		s.state.Up = false
		s.state.LastError = err.Error()
		bus := s.bus
		name := s.state.Name
		s.mu.Unlock()
		s.publish(bus, "dataplane.reconnect_failed", 0, name+": "+err.Error())
		return err
	}
	s.state.Up = true
	s.state.Generation = caps.Generation
	s.state.LastError = ""
	bus := s.bus
	name := s.state.Name
	gen := caps.Generation
	s.mu.Unlock()
	s.publish(bus, "dataplane.connected", gen, fmt.Sprintf("%s generation=%d", name, gen))
	return nil
}

// Start 执行一次 hello；失败时启动后台退避重连并返回本次错误。
func (s *Supervisor) Start(ctx context.Context) error {
	if s.dp == nil {
		return errors.New("dataplane: supervisor has no dataplane")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.Reconnect(ctx); err == nil {
		return nil
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.loopID++
	id := s.loopID
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	go s.retryLoop(loopCtx, id)
	return s.lastError()
}

func (s *Supervisor) lastError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.LastError == "" {
		return errors.New("dataplane: unavailable")
	}
	return errors.New(s.state.LastError)
}

func (s *Supervisor) retryLoop(ctx context.Context, id uint64) {
	defer s.wg.Done()
	delay := s.retryMin
	if delay <= 0 {
		delay = time.Second
	}
	max := s.retryMax
	if max <= 0 {
		max = 30 * time.Second
	}
	defer func() {
		s.mu.Lock()
		if s.loopID == id {
			s.cancel = nil
		}
		s.mu.Unlock()
	}()
	for {
		timer := s.clock.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		if err := s.Reconnect(ctx); err == nil {
			return
		}
		delay *= 2
		if delay > max {
			delay = max
		}
	}
}

func (s *Supervisor) publish(bus *event.Bus, kind string, gen uint64, msg string) {
	if bus == nil {
		return
	}
	bus.Publish(event.Event{Kind: kind, Generation: gen, Message: msg})
}

// Stop 标记离线；不主动关闭数据面进程。后台重试会随之停止。
func (s *Supervisor) Stop(ctx context.Context) error {
	_ = ctx
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.loopID++
	s.state.Up = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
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
