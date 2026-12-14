package autorate

import (
	"sync"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

// Mode 是 autorate 工作模式。
type Mode string

const (
	ModeOff         Mode = "off"
	ModeCakeIngress Mode = "cake-ingress"
	ModeCoDel       Mode = "codel"
	ModeHybrid      Mode = "hybrid"
)

// StateName 是控制器状态机。
type StateName string

const (
	StateInit      StateName = "init"
	StateProbe     StateName = "probe"
	StateStable    StateName = "stable"
	StateCongested StateName = "congested"
	StateHold      StateName = "hold"
	StateDrain     StateName = "drain"
	StateFallback  StateName = "fallback"
)

// Policy 是单链路控制律参数。
type Policy struct {
	Mode        Mode
	MinBps      uint64
	MaxBps      uint64
	InitialBps  uint64
	Target      time.Duration
	Interval    time.Duration
	RespectPeak bool
}

// CapacitySample 是数据面测得的 CAKE ingress 峰值样本。
// 与 dataplane.CapacitySample 字段一致；本包不 import dataplane，
// 由 reconcile 做映射，保持控制律可独立测试。
type CapacitySample struct {
	Seq              uint64
	At               time.Time
	EstimatedPeakBps uint64
	WindowsClosed    uint64
}

// Sample 是一个 tick 的输入。
type Sample struct {
	Link           string
	At             time.Time
	CurrentRateBps uint64
	PeakBps        uint64
	BaseDelay      time.Duration
	PeakDelay      time.Duration
	AvgDelay       time.Duration
	Packets        uint64
	Drops          uint64
	ECNMarks       uint64
	BacklogBytes   uint64
	Capacity       CapacitySample
	HasCapacity    bool
}

// Decision 是一个 tick 的输出。
type Decision struct {
	RateBps  uint64
	State    StateName
	Reason   string
	NoChange bool
}

// State 是控制器内部状态。
type State struct {
	Link         string
	Mode         Mode
	State        StateName
	RateBps      uint64
	PeakBps      uint64
	LastChange   time.Time
	LastIncrease time.Time
	LastRTT      time.Time
	ProbeCount   int
	HoldUntil    time.Time
}

// Controller 持有每个 link 的纯状态机。
// TODO(W-12): 实现 §7.3 状态机、双信号融合、死区/驻留/foldback。
type Controller struct {
	mu       sync.Mutex
	clock    clock.Clock
	policies map[string]Policy
	states   map[string]State
}

// New 创建控制器；policies 以逻辑链路名为键。
func New(c clock.Clock, policies map[string]Policy) *Controller {
	return &Controller{clock: c, policies: policies, states: make(map[string]State)}
}

// Tick 处理一个样本并返回决策。
//
// TODO(W-12): 当前保守地不改变速率，只初始化状态。
func (c *Controller) Tick(s Sample) Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	pol, ok := c.policies[s.Link]
	if !ok || pol.Mode == ModeOff {
		return Decision{RateBps: s.CurrentRateBps, State: StateInit, NoChange: true, Reason: "off"}
	}
	st, ok := c.states[s.Link]
	if !ok {
		st = State{Link: s.Link, Mode: pol.Mode, State: StateInit, RateBps: s.CurrentRateBps}
		c.states[s.Link] = st
	}
	return Decision{RateBps: st.RateBps, State: st.State, NoChange: true, Reason: "W-12: not implemented"}
}

// State 返回单链路状态快照。
func (c *Controller) State(link string) (State, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.states[link]
	return st, ok
}
