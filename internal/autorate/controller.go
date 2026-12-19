package autorate

import (
	"errors"
	"fmt"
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

// 控制律默认值与安全阈值，见 docs/DESIGN.md §7.3/§7.5。
const (
	DefaultMinBps    uint64 = 1_000_000
	DefaultMaxBps    uint64 = 1_000_000_000
	DefaultTarget           = 5 * time.Millisecond
	DefaultInterval         = 100 * time.Millisecond
	DefaultTick             = 250 * time.Millisecond
	ProbeWindows            = 4
	HoldWindows             = 2
	MaxApplyFailures        = 5
	quantumBps       uint64 = 1_000
	minProbeStepBps  uint64 = 64_000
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

// DefaultPolicy 返回 DESIGN §7.5 的单链路默认值。
// 默认模式为 off；只有显式选择模式后控制器才会改速率。
func DefaultPolicy(mode Mode) Policy {
	if mode == "" {
		mode = ModeOff
	}
	return Policy{
		Mode:        mode,
		MinBps:      DefaultMinBps,
		MaxBps:      DefaultMaxBps,
		InitialBps:  0,
		Target:      DefaultTarget,
		Interval:    DefaultInterval,
		RespectPeak: true,
	}
}

// ValidatePolicy 校验控制律参数；0 的上下限/target/interval 表示使用默认值。
func ValidatePolicy(pol Policy) error {
	switch pol.Mode {
	case "", ModeOff, ModeCakeIngress, ModeCoDel, ModeHybrid:
	default:
		return fmt.Errorf("autorate: unknown mode %q", pol.Mode)
	}
	minBps := pol.MinBps
	if minBps == 0 {
		minBps = DefaultMinBps
	}
	maxBps := pol.MaxBps
	if maxBps == 0 {
		maxBps = DefaultMaxBps
	}
	if minBps < 8 {
		return fmt.Errorf("autorate: min_bps %d must be >= 8", minBps)
	}
	if maxBps > 1_000_000_000_000 {
		return fmt.Errorf("autorate: max_bps %d must be <= 1e12", maxBps)
	}
	if minBps > maxBps {
		return fmt.Errorf("autorate: min_bps %d must be <= max_bps %d", minBps, maxBps)
	}
	if pol.InitialBps != 0 {
		if pol.InitialBps < minBps || pol.InitialBps > maxBps {
			return fmt.Errorf("autorate: initial_bps %d must be within [min_bps=%d, max_bps=%d]",
				pol.InitialBps, minBps, maxBps)
		}
	}
	if pol.Target < 0 || pol.Target > time.Second {
		return fmt.Errorf("autorate: target must be within [0, 1s], got %s", pol.Target)
	}
	if pol.Interval < 0 || pol.Interval > 10*time.Second {
		return fmt.Errorf("autorate: interval must be within [0, 10s], got %s", pol.Interval)
	}
	if pol.Target > 0 && pol.Interval > 0 && pol.Target > pol.Interval/2 {
		return fmt.Errorf("autorate: target %s must be <= interval/2 (%s)", pol.Target, pol.Interval/2)
	}
	return nil
}

// CapacitySample 是数据面测得的 CAKE ingress 峰值样本。
// 与 dataplane.CapacitySample 字段一致；本包不 import dataplane，
// 由上层做映射，保持控制律可独立测试。
type CapacitySample struct {
	Seq                 uint64
	At                  time.Time
	WindowBytes         uint64
	WindowDurationNS    int64
	PacketIntervalNS    int64
	AvgPacketIntervalNS int64
	// EstimatedPeakBps 是数据面内核等价 EWMA 的结果（bit/s），控制面的权威输入。
	EstimatedPeakBps uint64
	WindowsClosed    uint64
	LastWindowAt     time.Time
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
	// E2EBase/E2EPeak 为可选端到端 RTT 样本；0 表示无 e2e 能力。
	// 没有 e2e 样本时，BaseDelay/PeakDelay/AvgDelay 只是 sojourn 代理，
	// 不得对外宣称是端到端 RTT。
	E2EBase      time.Duration
	E2EPeak      time.Duration
	Packets      uint64
	Drops        uint64
	ECNMarks     uint64
	BacklogBytes uint64
	Capacity     CapacitySample
	HasCapacity  bool
}

// Decision 是一个 tick 的输出。
type Decision struct {
	RateBps   uint64
	State     StateName
	Reason    string
	NoChange  bool
	Disabled  bool
	Target    time.Duration
	Interval  time.Duration
	RTTSource string // sojourn | e2e
}

// State 是控制器内部状态。
type State struct {
	Link            string
	Mode            Mode
	State           StateName
	RateBps         uint64
	AppliedRateBps  uint64
	PeakBps         uint64
	PeakValid       bool
	Target          time.Duration
	Interval        time.Duration
	LastChange      time.Time
	LastIncrease    time.Time
	LastDecrease    time.Time
	LastRTT         time.Time
	ProbeCount      int
	HighDelayRuns   int
	HoldUntil       time.Time
	DecRuns         int
	Foldback        bool
	NoRTTRuns       int
	LastPackets     uint64
	LastDrops       uint64
	LastCapacitySeq uint64
	ApplyFailures   int
	Disabled        bool
	RTTSource       string
}

// Controller 持有每个 link 的纯状态机。
type Controller struct {
	mu       sync.Mutex
	clock    clock.Clock
	policies map[string]Policy
	states   map[string]State
}

// New 创建控制器；policies 以逻辑链路名为键。
func New(c clock.Clock, policies map[string]Policy) *Controller {
	if c == nil {
		c = clock.New()
	}
	copied := make(map[string]Policy, len(policies))
	for link, pol := range policies {
		copied[link] = normalizePolicy(pol)
	}
	return &Controller{clock: c, policies: copied, states: make(map[string]State)}
}

// SetPolicy 更新单链路策略；模式或参数变化会重置该链路的控制状态。
func (c *Controller) SetPolicy(link string, pol Policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pol = normalizePolicy(pol)
	if c.policies == nil {
		c.policies = make(map[string]Policy)
	}
	if old, ok := c.policies[link]; !ok || old != pol {
		// 保留当前速率但回 init 重新评估；删除旧状态，由下一次 Tick 重新建立。
		delete(c.states, link)
	}
	c.policies[link] = pol
}

// Policy 返回单链路策略副本。
func (c *Controller) Policy(link string) (Policy, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pol, ok := c.policies[link]
	return pol, ok
}

// Tick 处理一个样本并返回决策。
func (c *Controller) Tick(s Sample) Decision {
	c.mu.Lock()
	defer c.mu.Unlock()

	pol, ok := c.policies[s.Link]
	if !ok || pol.Mode == ModeOff || pol.Mode == "" {
		return Decision{
			RateBps: s.CurrentRateBps, State: StateInit, NoChange: true,
			Reason: "off", RTTSource: "sojourn",
		}
	}
	pol = normalizePolicy(pol)
	now := s.At
	if now.IsZero() {
		now = c.clock.Now()
	}

	st, exists := c.states[s.Link]
	if !exists || st.Mode != pol.Mode {
		// 新链路或模式切换：保留当前数据面速率，回到 init 重新评估。
		rate := s.CurrentRateBps
		st = State{
			Link:           s.Link,
			Mode:           pol.Mode,
			State:          StateInit,
			RateBps:        rate,
			AppliedRateBps: rate,
			LastChange:     now,
			LastIncrease:   now,
			RTTSource:      "sojourn",
		}
	}
	st.Mode = pol.Mode
	st.Link = s.Link
	st.RTTSource = "sojourn"

	if st.Disabled {
		st.State = StateFallback
		st.LastPackets = s.Packets
		st.LastDrops = s.Drops
		rate := st.RateBps
		if rate == 0 {
			rate = s.CurrentRateBps
			st.RateBps = rate
		}
		c.states[s.Link] = st
		return Decision{
			RateBps: rate, State: StateFallback, NoChange: true,
			Reason: "disabled after repeated apply failures", Disabled: true, RTTSource: st.RTTSource,
		}
	}

	rttMode := pol.Mode == ModeCoDel || pol.Mode == ModeHybrid
	capacityMode := pol.Mode == ModeCakeIngress || pol.Mode == ModeHybrid

	// 1) 读取并校验 CAKE 峰值样本；Seq 倒退视为乱序/陈旧样本，忽略。
	peak := st.PeakBps
	peakValid := st.PeakValid
	if s.HasCapacity && s.Capacity.EstimatedPeakBps > 0 {
		seq := s.Capacity.Seq
		if seq == 0 || st.LastCapacitySeq == 0 || seq >= st.LastCapacitySeq {
			if seq > 0 {
				st.LastCapacitySeq = seq
			}
			peak = s.Capacity.EstimatedPeakBps
			peakValid = true
		}
	}
	if s.PeakBps > 0 && !peakValid {
		peak = s.PeakBps
		peakValid = true
	}
	if !peakValid && !capacityMode {
		// codel 模式不凭空声明容量；fallback 仅在确有峰值信号时钳制。
		peak = 0
	}
	st.PeakBps = peak
	st.PeakValid = peakValid

	// 2) 双信号融合的时间目标、interval 与 standing queue 代理。
	base := s.BaseDelay
	e2e := s.E2EBase > 0
	if e2e && (base <= 0 || s.E2EBase < base) {
		base = s.E2EBase
	}
	qdelay := s.PeakDelay
	if e2e {
		if e := s.E2EPeak - s.E2EBase; e > qdelay {
			qdelay = e
		}
	}
	if qdelay < 0 {
		qdelay = 0
	}
	target := pol.Target
	if target <= 0 {
		calcBase := base
		if e2e {
			calcBase = s.E2EBase
		}
		if calcBase > 0 {
			target = clampDuration(calcBase*5/100, time.Millisecond, 20*time.Millisecond)
		} else {
			target = DefaultTarget
		}
	}
	interval := pol.Interval
	if interval <= 0 {
		interval = clampDuration(maxDuration(DefaultInterval, 8*target), DefaultInterval, time.Second)
	}
	st.Target = target
	st.Interval = interval

	// 3) 计数器增量与丢包率（输入计数器为累计值）。
	var deltaPkts, deltaDrops uint64
	if exists {
		if s.Packets >= st.LastPackets {
			deltaPkts = s.Packets - st.LastPackets
		}
		if s.Drops >= st.LastDrops {
			deltaDrops = s.Drops - st.LastDrops
		}
	}
	st.LastPackets = s.Packets
	st.LastDrops = s.Drops
	dropRate := 0.0
	if total := deltaPkts; total > 0 {
		dropRate = float64(deltaDrops) / float64(total)
	} else if deltaDrops > 0 {
		dropRate = 1
	}

	// 4) RTT 样本存在性与 rtt_source 标注。
	hasRTT := s.BaseDelay > 0 || s.PeakDelay > 0 || s.AvgDelay > 0 || s.E2EBase > 0 || s.E2EPeak > 0
	hasE2E := s.E2EBase > 0
	if hasRTT {
		st.LastRTT = now
		if hasE2E {
			st.RTTSource = "e2e"
		}
	}

	ceiling := pol.MaxBps
	if pol.RespectPeak && peakValid && peak > 0 {
		ceiling = PeakCeiling(pol.MaxBps, peak)
	}
	if ceiling < pol.MinBps {
		ceiling = pol.MinBps
	}

	// 5) Init：选择初始速率并进入 probe。
	if st.State == StateInit {
		if hasRTT {
			st.NoRTTRuns = 0
		} else {
			st.NoRTTRuns++
		}
		initial := pickInitial(pol, peak, peakValid)
		targetRate := clampRate(initial, pol, ceiling)
		changed := setInitRate(&st, targetRate, now)
		st.State = StateProbe
		st.ProbeCount = 0
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, Reason: "init",
			NoChange: !changed, Target: target, Interval: interval, RTTSource: st.RTTSource,
		}
	}

	// 5.5) 峰值/上限硬钳制：respect_peak 下调后立即生效，不等下一次状态转换。
	clamped := false
	if st.RateBps > ceiling {
		next := clampRate(ceiling, pol, ceiling)
		if next != st.RateBps {
			st.RateBps = next
			st.LastChange = now
			clamped = true
		}
	}

	// 6) 空闲/无包窗口：保持速率，不因 0 样本降速或触发 fallback。
	// 以包/丢包增量和 backlog 判定空闲，即使旧 EWMA 延迟非零也不误判。
	idle := deltaPkts == 0 && deltaDrops == 0 && s.BacklogBytes == 0
	if idle {
		st.NoRTTRuns = 0
		st.ProbeCount = 0
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, NoChange: !clamped,
			Reason: "idle", Target: target, Interval: interval, RTTSource: st.RTTSource,
		}
	}

	// 7) RTT 缺失 fallback：连续 3 窗无样本时只用 CAKE 峰值；有样本后回 init。
	if rttMode && !hasRTT {
		st.NoRTTRuns++
	} else if hasRTT {
		st.NoRTTRuns = 0
	}
	if rttMode && st.State == StateFallback && hasRTT {
		st.State = StateInit
		st.ProbeCount = 0
	}
	if rttMode && !hasRTT && st.NoRTTRuns >= 3 {
		targetRate := st.RateBps
		if peakValid && peak > 0 {
			targetRate = PeakCeiling(pol.MaxBps, peak)
		}
		changed := setRateDirect(&st, clampRate(targetRate, pol, ceiling), now)
		st.State = StateFallback
		st.ProbeCount = 0
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, Reason: "fallback: no rtt samples",
			NoChange: !(changed || clamped), Target: target, Interval: interval, RTTSource: st.RTTSource,
		}
	}
	if st.State == StateFallback && capacityMode && !rttMode {
		// cake-ingress 模式不进入 fallback。
		st.State = StateProbe
	}
	if st.State == StateInit {
		// 从 fallback 恢复后重新走 init 选择速率。
		initial := pickInitial(pol, peak, peakValid)
		changed := setInitRate(&st, clampRate(initial, pol, ceiling), now)
		st.State = StateProbe
		st.ProbeCount = 0
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, Reason: "init",
			NoChange: !(changed || clamped), Target: target, Interval: interval, RTTSource: st.RTTSource,
		}
	}

	// 8) Drain 判定：backlog > 2*BDP 或 qdelay > 8*target，一次性减半后进入 hold。
	bdpBytes := 0.0
	if base > 0 {
		bdpBytes = float64(st.RateBps) / 8 * base.Seconds()
	}
	drainCondition := qdelay > 8*target || (bdpBytes > 0 && float64(s.BacklogBytes) > 2*bdpBytes)
	if drainCondition && (st.State == StateProbe || st.State == StateStable) {
		targetRate := st.RateBps / 2
		if targetRate < pol.MinBps {
			targetRate = pol.MinBps
		}
		changed := applyTargetRate(&st, targetRate, pol, ceiling, now, rateChangeOpts{drain: true})
		st.State = StateDrain
		st.HoldUntil = now.Add(HoldWindows * DefaultTick)
		st.ProbeCount = 0
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, Reason: "drain",
			NoChange: !(changed || clamped), Target: target, Interval: interval, RTTSource: st.RTTSource,
		}
	}

	// 丢包信号：>2% 直接反应；0.5%~2% 仅在同时有排队延迟时反应，
	// 避免 1% 随机丢包在低延迟链路造成误降速/振荡（§7.7 验收向量）。
	lossReaction := dropRate > 0.02 || (dropRate > 0.005 && qdelay > target)
	// 连续排队窗口计数（§7.3：qdelay > 2*target 连续 2 窗才进入 congested）。
	if qdelay > 2*target {
		st.HighDelayRuns++
	} else {
		st.HighDelayRuns = 0
	}
	congestedNow := st.HighDelayRuns >= 2 || lossReaction
	reason := ""
	changed := false

	switch st.State {
	case StateDrain:
		if now.Before(st.HoldUntil) {
			st.State = StateHold
			reason = "drain-hold"
		} else {
			st.State = StateProbe
			st.ProbeCount = 0
			reason = "drain-done"
		}
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, NoChange: !clamped,
			Reason: reason, Target: target, Interval: interval, RTTSource: st.RTTSource,
		}

	case StateCongested:
		if now.Before(st.HoldUntil) {
			st.State = StateHold
			reason = "hold"
		} else {
			st.State = StateProbe
			st.ProbeCount = 0
			reason = "hold-done"
		}
		c.states[s.Link] = st
		return Decision{
			RateBps: st.RateBps, State: st.State, NoChange: !clamped,
			Reason: reason, Target: target, Interval: interval, RTTSource: st.RTTSource,
		}

	case StateProbe:
		switch {
		case congestedNow:
			factorNum, factorDen := uint64(15), uint64(16)
			if qdelay > 4*target {
				factorNum, factorDen = 7, 8
			} else if capacityMode && !rttMode && dropRate > 0.02 {
				factorNum, factorDen = 7, 8
			}
			next := mulDiv(st.RateBps, factorNum, factorDen)
			changed = applyTargetRate(&st, next, pol, ceiling, now, rateChangeOpts{})
			st.State = StateCongested
			st.HoldUntil = now.Add(HoldWindows * DefaultTick)
			st.ProbeCount = 0
			st.HighDelayRuns = 0
			if qdelay > 4*target {
				reason = "congested: severe delay"
			} else {
				reason = "congested"
			}
		case qdelay >= target && qdelay <= 2*target:
			st.State = StateStable
			st.ProbeCount = 0
			reason = "stable"
		default:
			// qdelay < target（或 cake-ingress 无 RTT 信号）且丢包低。
			lowLoss := dropRate < 0.001
			lowDelay := !rttMode || qdelay < target
			if lowDelay && lowLoss {
				st.ProbeCount++
				if st.ProbeCount >= ProbeWindows && now.Sub(st.LastIncrease) >= time.Second {
					// probe_windows=4 窗聚合为一次增加，仍受 1s 增加间隔与
					// 25% 单步上限约束；foldback 时步长减半。
					step := st.RateBps / 32
					if step < minProbeStepBps {
						step = minProbeStepBps
					}
					step *= ProbeWindows
					if st.Foldback {
						step /= 2
						st.Foldback = false
						if step < quantumBps {
							step = quantumBps
						}
					}
					next := saturatingAdd(st.RateBps, step)
					if ceiling > 0 && next > ceiling {
						next = ceiling
					}
					changed = applyTargetRate(&st, next, pol, ceiling, now, rateChangeOpts{})
					st.ProbeCount = 0
					reason = "probe"
				} else {
					reason = "probe-hold"
				}
			} else {
				reason = "probe-hold"
				if st.ProbeCount > ProbeWindows {
					st.ProbeCount = ProbeWindows
				}
			}
		}

	case StateStable:
		switch {
		case congestedNow:
			factorNum, factorDen := uint64(15), uint64(16)
			if qdelay > 4*target {
				factorNum, factorDen = 7, 8
			}
			next := mulDiv(st.RateBps, factorNum, factorDen)
			changed = applyTargetRate(&st, next, pol, ceiling, now, rateChangeOpts{})
			st.State = StateCongested
			st.HoldUntil = now.Add(HoldWindows * DefaultTick)
			st.ProbeCount = 0
			st.HighDelayRuns = 0
			reason = "congested"
		case qdelay < target && dropRate < 0.001:
			st.ProbeCount++
			reason = "stable-low-delay"
			if st.ProbeCount >= ProbeWindows {
				st.State = StateProbe
				st.ProbeCount = 0
				reason = "probe"
			}
		default:
			reason = "stable"
			st.ProbeCount = 0
		}

	case StateHold:
		if now.Before(st.HoldUntil) {
			st.State = StateHold
			reason = "hold"
		} else {
			st.State = StateProbe
			st.ProbeCount = 0
			reason = "hold-done"
		}

	default:
		st.State = StateInit
		reason = "reset"
	}

	c.states[s.Link] = st
	return Decision{
		RateBps: st.RateBps, State: st.State, Reason: reason,
		NoChange: !(changed || clamped), Target: target, Interval: interval, RTTSource: st.RTTSource,
	}
}

// RecordApplyFailure 记录一次数据面 apply 失败；连续 5 次后自动关闭该链路。
// 若已有成功应用过的速率，则回滚控制器内部速率到上一 apply 成功值，
// 保持数据面与控制面一致。返回 true 表示本次调用触发了 fail-safe 关闭。
func (c *Controller) RecordApplyFailure(link string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[link]
	st.Link = link
	st.ApplyFailures++
	if st.AppliedRateBps > 0 && st.RateBps != st.AppliedRateBps {
		st.RateBps = st.AppliedRateBps
		st.State = StateProbe
		st.ProbeCount = 0
	}
	if st.ApplyFailures >= MaxApplyFailures {
		st.Disabled = true
		st.State = StateFallback
		c.states[link] = st
		return true
	}
	c.states[link] = st
	return false
}

// RecordApplySuccess 清除连续 apply 失败计数，并把当前决策速率标记为
// 数据面已接受速率。
func (c *Controller) RecordApplySuccess(link string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[link]
	st.ApplyFailures = 0
	if st.RateBps > 0 {
		st.AppliedRateBps = st.RateBps
	}
	c.states[link] = st
}

// State 返回单链路状态快照。
func (c *Controller) State(link string) (State, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.states[link]
	return st, ok
}

// ConsecutiveApplyFailures 返回仍有连续 apply 失败（或已 fail-safe 关闭）的
// 链路及计数副本，供 /v1/readyz 联合健康检查使用。
func (c *Controller) ConsecutiveApplyFailures() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int)
	for link, st := range c.states {
		if st.ApplyFailures > 0 {
			out[link] = st.ApplyFailures
		} else if st.Disabled {
			out[link] = MaxApplyFailures
		}
	}
	return out
}

func pickInitial(pol Policy, peak uint64, peakValid bool) uint64 {
	if pol.InitialBps > 0 {
		return pol.InitialBps
	}
	if peakValid && peak > 0 {
		return PeakCeiling(pol.MaxBps, peak)
	}
	maxBps := pol.MaxBps
	if maxBps == 0 {
		maxBps = DefaultMaxBps
	}
	return maxBps / 2
}

func setInitRate(st *State, target uint64, now time.Time) bool {
	if st.RateBps == target {
		return false
	}
	st.RateBps = target
	st.LastChange = now
	st.LastIncrease = now
	return true
}

func setRateDirect(st *State, target uint64, now time.Time) bool {
	if st.RateBps == target {
		return false
	}
	prev := st.RateBps
	st.RateBps = target
	st.LastChange = now
	if target > prev {
		st.LastIncrease = now
	}
	return true
}

type rateChangeOpts struct {
	drain bool
}

// applyTargetRate 负责钳制、25% 单步上限、增加门控、3% 死区、量化与
// foldback 记录。返回速率是否变化。
func applyTargetRate(st *State, target uint64, pol Policy, ceiling uint64, now time.Time, opts rateChangeOpts) bool {
	current := st.RateBps
	next := clampRate(target, pol, ceiling)
	if current == 0 {
		st.RateBps = next
		st.LastChange = now
		st.LastIncrease = now
		return next != 0
	}
	if !opts.drain {
		up := saturatingAdd(current, current/4)
		if up <= current {
			up = current
		}
		down := current - current/4
		if down == 0 {
			down = 1
		}
		if next > up {
			next = up
		}
		if next < down {
			next = down
		}
		next = clampRate(next, pol, ceiling)
	}
	if !opts.drain && next > current && now.Sub(st.LastIncrease) < time.Second {
		next = current
	}
	if current > 0 && next != current {
		diff := next - current
		if next < current {
			diff = current - next
		}
		if diff*100 < current*3 {
			next = current
		}
	}
	// 安全钳制优先于死区：峰值/下限是硬边界，不因 <3% 死区而越过。
	if ceiling > 0 && current > ceiling && next == current {
		next = clampRate(ceiling, pol, ceiling)
	}
	floor := pol.MinBps
	if floor == 0 {
		floor = DefaultMinBps
	}
	if current < floor && next == current {
		next = clampRate(floor, pol, ceiling)
	}
	if next == current {
		return false
	}
	if next < current {
		if !st.LastDecrease.IsZero() && now.Sub(st.LastDecrease) < 10*time.Second {
			st.DecRuns++
		} else {
			st.DecRuns = 1
		}
		st.LastDecrease = now
		if st.DecRuns >= 2 {
			st.Foldback = true
		}
	} else {
		st.DecRuns = 0
	}
	st.RateBps = next
	st.LastChange = now
	if next > current {
		st.LastIncrease = now
	}
	return true
}

func normalizePolicy(pol Policy) Policy {
	if pol.MinBps == 0 {
		pol.MinBps = DefaultMinBps
	}
	if pol.MaxBps == 0 {
		pol.MaxBps = DefaultMaxBps
	}
	if pol.MaxBps < pol.MinBps {
		pol.MaxBps = pol.MinBps
	}
	return pol
}

func clampRate(v uint64, pol Policy, ceiling uint64) uint64 {
	floor := pol.MinBps
	if floor == 0 {
		floor = DefaultMinBps
	}
	maxAllowed := pol.MaxBps
	if maxAllowed == 0 || maxAllowed < floor {
		maxAllowed = floor
	}
	if ceiling > 0 && ceiling < maxAllowed {
		if ceiling < floor {
			maxAllowed = floor
		} else {
			maxAllowed = ceiling
		}
	}
	if v < floor {
		v = floor
	}
	if v > maxAllowed {
		v = maxAllowed
	}
	v = quantizeBps(v)
	if v < floor {
		v = quantizeUpBps(floor)
		if v > maxAllowed {
			v = maxAllowed
		}
	}
	if v > maxAllowed {
		v = maxAllowed
	}
	if v == 0 {
		v = floor
		if v == 0 {
			v = quantumBps
		}
	}
	return v
}

func quantizeBps(v uint64) uint64 {
	return (v + quantumBps/2) / quantumBps * quantumBps
}

func quantizeUpBps(v uint64) uint64 {
	return (v + quantumBps - 1) / quantumBps * quantumBps
}

func mulDiv(v, num, den uint64) uint64 {
	if den == 0 {
		return v
	}
	q := v / den
	r := v % den
	return q*num + r*num/den
}

func saturatingAdd(a, b uint64) uint64 {
	if ^uint64(0)-a < b {
		return ^uint64(0)
	}
	return a + b
}

func clampDuration(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// String 便于日志与测试诊断。
func (s State) String() string {
	return fmt.Sprintf("link=%s mode=%s state=%s rate=%d peak=%d",
		s.Link, s.Mode, s.State, s.RateBps, s.PeakBps)
}

// ErrUnknownLink 表示策略中不存在目标链路。
var ErrUnknownLink = errors.New("autorate: unknown link")
