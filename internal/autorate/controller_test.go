package autorate

import (
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

const testPeakBps = uint64(100_000_000)

func testHybridPolicy() Policy {
	return Policy{
		Mode:        ModeHybrid,
		MinBps:      1_000_000,
		MaxBps:      1_000_000_000,
		InitialBps:  20_000_000,
		Target:      time.Millisecond,
		Interval:    100 * time.Millisecond,
		RespectPeak: true,
	}
}

// queueDelay 是测试用的确定性队列延迟模型：速率低于 95% 容量时保持
// 0.2ms 放置延迟（p95 < 20ms），只有超过容量才出现明显 standing queue。
func queueDelay(rate, peak uint64) time.Duration {
	if peak == 0 || rate <= peak*95/100 {
		return 200 * time.Microsecond
	}
	excess := float64(rate-peak) / float64(peak)
	d := time.Duration((1 + excess*100) * float64(time.Millisecond))
	if d > 500*time.Millisecond {
		d = 500 * time.Millisecond
	}
	return d
}

type simState struct {
	ctrl    *Controller
	clk     *clock.VirtualClock
	policy  Policy
	rate    uint64
	packets uint64
	drops   uint64
	seq     uint64
	now     time.Time
}

func newHybridSim(pol Policy) *simState {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	return &simState{
		ctrl:   ctrl,
		clk:    clk,
		policy: pol,
		rate:   20_000_000,
		now:    clk.Now(),
	}
}

// step 推进一个 250ms tick；peak 为 0 表示没有容量样本。
func (s *simState) step(t *testing.T, peak uint64, base, qdelay time.Duration, pkts, drops uint64) Decision {
	t.Helper()
	s.clk.Advance(250 * time.Millisecond)
	s.now = s.clk.Now()
	s.packets += pkts
	s.drops += drops
	s.seq++
	sample := Sample{
		Link:           "wan0",
		At:             s.now,
		CurrentRateBps: s.rate,
		BaseDelay:      base,
		PeakDelay:      qdelay,
		AvgDelay:       qdelay,
		Packets:        s.packets,
		Drops:          s.drops,
	}
	if peak > 0 {
		sample.HasCapacity = true
		sample.Capacity = CapacitySample{
			Seq:              s.seq,
			At:               s.now,
			EstimatedPeakBps: peak,
		}
	}
	dec := s.ctrl.Tick(sample)
	if dec.RateBps == 0 && s.policy.Mode != ModeOff {
		t.Fatalf("tick produced zero rate: %+v", dec)
	}
	s.rate = dec.RateBps
	return dec
}

func TestPolicyDefaultsAndValidation(t *testing.T) {
	pol := DefaultPolicy("")
	if pol.Mode != ModeOff || pol.MinBps != DefaultMinBps || pol.MaxBps != DefaultMaxBps ||
		pol.Target != DefaultTarget || pol.Interval != DefaultInterval || !pol.RespectPeak {
		t.Fatalf("default policy = %+v", pol)
	}
	if err := ValidatePolicy(pol); err != nil {
		t.Fatalf("default policy invalid: %v", err)
	}
	bad := []Policy{
		{Mode: "bogus"},
		{Mode: ModeHybrid, MinBps: 4},
		{Mode: ModeHybrid, MinBps: 1000, MaxBps: 100},
		{Mode: ModeHybrid, MinBps: 1000, MaxBps: 2000, InitialBps: 3000},
		{Mode: ModeHybrid, Target: 60 * time.Millisecond, Interval: 100 * time.Millisecond},
	}
	for i, pol := range bad {
		if err := ValidatePolicy(pol); err == nil {
			t.Fatalf("bad policy %d accepted: %+v", i, pol)
		}
	}
}

func TestOffModeNeverChangesRate(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	ctrl := New(clk, map[string]Policy{"wan0": DefaultPolicy(ModeOff)})
	for i := 0; i < 8; i++ {
		clk.Advance(250 * time.Millisecond)
		dec := ctrl.Tick(Sample{
			Link: "wan0", At: clk.Now(), CurrentRateBps: 20_000_000,
			BaseDelay: 20 * time.Millisecond, PeakDelay: 500 * time.Millisecond,
			Packets: uint64(i+1) * 100, Drops: uint64(i+1) * 10,
			HasCapacity: true, Capacity: CapacitySample{Seq: uint64(i + 1), EstimatedPeakBps: testPeakBps},
		})
		if dec.RateBps != 20_000_000 || !dec.NoChange || dec.Reason != "off" {
			t.Fatalf("tick %d = %+v", i, dec)
		}
	}
	if _, ok := ctrl.State("wan0"); ok {
		t.Fatal("off mode must not create a controller state")
	}
}

func TestVirtualClockConvergence(t *testing.T) {
	sim := newHybridSim(testHybridPolicy())
	sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0) // init
	maxRate := sim.rate
	var delays []time.Duration
	// 剩余 30s（120 个 250ms tick）。
	for i := 0; i < 120; i++ {
		q := queueDelay(sim.rate, testPeakBps)
		delays = append(delays, q)
		dec := sim.step(t, testPeakBps, 20*time.Millisecond, q, 2500, 0)
		if dec.RTTSource != "sojourn" {
			t.Fatalf("rtt_source = %q, want sojourn", dec.RTTSource)
		}
		if sim.rate > maxRate {
			maxRate = sim.rate
		}
	}
	if sim.rate < 90_000_000 || sim.rate > 100_000_000 {
		t.Fatalf("rate after 30s = %d, want [90,100] Mbit/s", sim.rate)
	}
	if maxRate > 105_000_000 {
		t.Fatalf("max rate = %d exceeds 105 Mbit/s", maxRate)
	}
	// p95 队列延迟 < 20ms。
	over := 0
	for _, d := range delays {
		if d >= 20*time.Millisecond {
			over++
		}
	}
	if float64(over)/float64(len(delays)) > 0.05 {
		t.Fatalf("p95 queue delay too high: %d/%d samples >= 20ms", over, len(delays))
	}
	st, ok := sim.ctrl.State("wan0")
	if !ok || st.RateBps != sim.rate || st.PeakBps != testPeakBps {
		t.Fatalf("state = %+v ok=%v rate=%d", st, ok, sim.rate)
	}
}

func TestAntiBufferbloatAndRecovery(t *testing.T) {
	sim := newHybridSim(testHybridPolicy())
	sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
	for i := 0; i < 60; i++ {
		q := queueDelay(sim.rate, testPeakBps)
		sim.step(t, testPeakBps, 20*time.Millisecond, q, 2500, 0)
	}
	pre := sim.rate
	if pre < 90_000_000 {
		t.Fatalf("pre-injection rate = %d, want converged", pre)
	}

	// 注入 500ms standing queue 持续 2s。
	for i := 0; i < 8; i++ {
		sim.step(t, testPeakBps, 20*time.Millisecond, 500*time.Millisecond, 2500, 0)
	}
	if sim.rate*100 > pre*75 {
		t.Fatalf("rate after 2s bloat = %d, want <= 75%% of %d", sim.rate, pre)
	}

	// 延迟回落，30s 内恢复到初始值的 80% 以上。
	for i := 0; i < 120; i++ {
		sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
	}
	if sim.rate*100 < pre*80 {
		t.Fatalf("rate after recovery = %d, want >= 80%% of %d", sim.rate, pre)
	}
}

func TestIdleHoldsRateForFiveSeconds(t *testing.T) {
	sim := newHybridSim(testHybridPolicy())
	sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
	for i := 0; i < 60; i++ {
		sim.step(t, testPeakBps, 20*time.Millisecond, queueDelay(sim.rate, testPeakBps), 2500, 0)
	}
	pre := sim.rate

	// 无包 5s（20 tick）；故意保留陈旧延迟信号，验证空闲判定优先于
	// congestion/drain/fallback，不因 0 包降速。
	for i := 0; i < 20; i++ {
		dec := sim.step(t, testPeakBps, 20*time.Millisecond, 30*time.Millisecond, 0, 0)
		if dec.Reason != "idle" || !dec.NoChange || dec.RateBps != pre || dec.State == StateFallback {
			t.Fatalf("idle tick %d = %+v, want hold at %d", i, dec, pre)
		}
	}

	// 恢复后不超调 >10%。
	maxRate := sim.rate
	for i := 0; i < 40; i++ {
		sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
		if sim.rate > maxRate {
			maxRate = sim.rate
		}
	}
	if maxRate > pre+pre/10 {
		t.Fatalf("post-idle max rate = %d exceeds 110%% of %d", maxRate, pre)
	}
}

func TestOnePercentLossDoesNotCollapseRate(t *testing.T) {
	sim := newHybridSim(testHybridPolicy())
	sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
	for i := 0; i < 60; i++ {
		sim.step(t, testPeakBps, 20*time.Millisecond, queueDelay(sim.rate, testPeakBps), 2500, 0)
	}
	pre := sim.rate
	minRate := pre
	for i := 0; i < 80; i++ { // 20s
		sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 100, 1)
		if sim.rate < minRate {
			minRate = sim.rate
		}
	}
	if minRate*2 < pre {
		t.Fatalf("1%% loss collapsed rate: pre=%d min=%d", pre, minRate)
	}
}

func TestFivePercentLossDecreasesWithoutOscillation(t *testing.T) {
	pol := testHybridPolicy()
	pol.InitialBps = 50_000_000
	sim := newHybridSim(pol)
	sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 2500, 0)
	start := sim.rate
	prev := start
	increases := 0
	for i := 0; i < 80; i++ { // 20s 持续 5% 丢包
		sim.step(t, testPeakBps, 20*time.Millisecond, 200*time.Microsecond, 100, 5)
		if sim.rate > prev {
			increases++
		}
		prev = sim.rate
		if sim.rate == 0 || sim.rate < pol.MinBps {
			t.Fatalf("tick %d rate = %d, want >= min_bps", i, sim.rate)
		}
	}
	if sim.rate >= start {
		t.Fatalf("5%% loss did not reduce rate: start=%d end=%d", start, sim.rate)
	}
	if increases != 0 {
		t.Fatalf("5%% loss oscillated: %d increases, end=%d", increases, sim.rate)
	}
}

func TestFallbackAfterThreeNoRTTWindows(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	rate := uint64(20_000_000)
	var packets uint64
	var states []StateName
	for i := 0; i < 3; i++ {
		clk.Advance(250 * time.Millisecond)
		packets += 100
		dec := ctrl.Tick(Sample{
			Link: "wan0", At: clk.Now(), CurrentRateBps: rate, Packets: packets,
			HasCapacity: true,
			Capacity:    CapacitySample{Seq: uint64(i + 1), At: clk.Now(), EstimatedPeakBps: testPeakBps},
		})
		if dec.RateBps == 0 {
			t.Fatalf("tick %d produced zero rate", i)
		}
		rate = dec.RateBps
		states = append(states, dec.State)
	}
	if states[2] != StateFallback {
		t.Fatalf("states = %v, want fallback on 3rd window", states)
	}
	if rate != PeakCeiling(pol.MaxBps, testPeakBps) {
		t.Fatalf("fallback rate = %d, want %d", rate, PeakCeiling(pol.MaxBps, testPeakBps))
	}

	// RTT 样本恢复后离开 fallback 并回到 init/probe。
	clk.Advance(250 * time.Millisecond)
	packets += 100
	dec := ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: rate, BaseDelay: 20 * time.Millisecond,
		PeakDelay: 200 * time.Microsecond, Packets: packets,
	})
	if dec.State == StateFallback || dec.State != StateProbe {
		t.Fatalf("recovered state = %+v, want probe", dec)
	}
	if dec.RateBps == 0 {
		t.Fatal("recovered rate is zero")
	}
}

func TestFallbackWithoutPeakKeepsNonZeroRate(t *testing.T) {
	for _, mode := range []Mode{ModeHybrid, ModeCoDel} {
		clk := clock.NewVirtual(time.Unix(0, 0).UTC())
		pol := testHybridPolicy()
		pol.Mode = mode
		ctrl := New(clk, map[string]Policy{"wan0": pol})
		rate := uint64(20_000_000)
		var packets uint64
		for i := 0; i < 4; i++ {
			clk.Advance(250 * time.Millisecond)
			packets += 100
			dec := ctrl.Tick(Sample{Link: "wan0", At: clk.Now(), CurrentRateBps: rate, Packets: packets})
			if dec.RateBps == 0 {
				t.Fatalf("mode %s tick %d rate=0 dec=%+v", mode, i, dec)
			}
			rate = dec.RateBps
		}
		if rate < pol.MinBps {
			t.Fatalf("mode %s rate=%d below min=%d", mode, rate, pol.MinBps)
		}
	}
}

func TestCapacitySampleSeqOutOfOrderIgnored(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	pol.InitialBps = 20_000_000
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	rate := uint64(20_000_000)
	var packets uint64
	tick := func(seq, peak uint64) Decision {
		clk.Advance(250 * time.Millisecond)
		packets += 100
		dec := ctrl.Tick(Sample{
			Link: "wan0", At: clk.Now(), CurrentRateBps: rate,
			BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
			Packets:     packets,
			HasCapacity: true,
			Capacity:    CapacitySample{Seq: seq, At: clk.Now(), EstimatedPeakBps: peak},
		})
		rate = dec.RateBps
		return dec
	}
	tick(10, testPeakBps)
	st, _ := ctrl.State("wan0")
	if st.PeakBps != testPeakBps {
		t.Fatalf("initial peak = %d", st.PeakBps)
	}
	tick(5, 500_000_000)
	st, _ = ctrl.State("wan0")
	if st.PeakBps != testPeakBps {
		t.Fatalf("out-of-order seq changed peak to %d", st.PeakBps)
	}
	tick(11, 80_000_000)
	st, _ = ctrl.State("wan0")
	if st.PeakBps != 80_000_000 {
		t.Fatalf("new seq peak = %d, want 80M", st.PeakBps)
	}
	if st.RateBps > PeakCeiling(pol.MaxBps, 80_000_000) {
		t.Fatalf("rate %d not clamped to new peak ceiling %d", st.RateBps, PeakCeiling(pol.MaxBps, 80_000_000))
	}
}

func TestDrainCongestedHoldStateMachine(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	pol.InitialBps = 100_000_000
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	now := clk.Now()
	ctrl.states["wan0"] = State{
		Link: "wan0", Mode: pol.Mode, State: StateProbe, RateBps: 100_000_000,
		AppliedRateBps: 100_000_000, LastChange: now, LastIncrease: now,
		LastPackets: 1000, RTTSource: "sojourn",
	}
	// qdelay > 8*target -> drain 一次性减半，进入 drain。
	clk.Advance(250 * time.Millisecond)
	dec := ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 100_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 20 * time.Millisecond,
		Packets: 1100,
	})
	if dec.State != StateDrain || dec.RateBps != 50_000_000 || dec.NoChange {
		t.Fatalf("drain decision = %+v", dec)
	}
	// hold 期间不增加；hold 结束后回 probe。
	clk.Advance(250 * time.Millisecond)
	dec = ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 50_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
		Packets: 1200,
	})
	if dec.RateBps != 50_000_000 || !dec.NoChange || dec.State == StateProbe {
		t.Fatalf("drain hold = %+v", dec)
	}
	for i := 0; i < 4; i++ {
		clk.Advance(250 * time.Millisecond)
		dec = ctrl.Tick(Sample{
			Link: "wan0", At: clk.Now(), CurrentRateBps: dec.RateBps,
			BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
			Packets: 1300 + uint64(i)*100,
		})
		if dec.RateBps > 50_000_000 {
			t.Fatalf("increased during drain hold: %+v", dec)
		}
	}
	if dec.State != StateProbe {
		t.Fatalf("state after drain hold = %s, want probe", dec.State)
	}
}

func TestCongestionNeedsTwoHighDelayWindows(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	pol.InitialBps = 100_000_000
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	now := clk.Now()
	ctrl.states["wan0"] = State{
		Link: "wan0", Mode: pol.Mode, State: StateProbe, RateBps: 100_000_000,
		AppliedRateBps: 100_000_000, LastChange: now, LastIncrease: now,
		LastPackets: 1000, RTTSource: "sojourn",
	}
	// qdelay = 3ms：>2*target 但 <=4*target，不触发 drain。
	clk.Advance(250 * time.Millisecond)
	dec := ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 100_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 3 * time.Millisecond,
		Packets: 1100,
	})
	if dec.State == StateCongested || dec.RateBps != 100_000_000 {
		t.Fatalf("first high-delay window cut too early: %+v", dec)
	}
	clk.Advance(250 * time.Millisecond)
	dec = ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 100_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 3 * time.Millisecond,
		Packets: 1200,
	})
	if dec.State != StateCongested {
		t.Fatalf("second high-delay window state = %+v, want congested", dec)
	}
	want := mulDiv(100_000_000, 15, 16)
	if dec.RateBps != want {
		t.Fatalf("congested rate = %d, want %d", dec.RateBps, want)
	}
}

func TestE2EFusionAndSojournLabel(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	pol.Target = 0 // 自动计算：e2e_base*5% = 5ms
	pol.InitialBps = 100_000_000
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	now := clk.Now()
	ctrl.states["wan0"] = State{
		Link: "wan0", Mode: pol.Mode, State: StateProbe, RateBps: 100_000_000,
		AppliedRateBps: 100_000_000, LastChange: now, LastIncrease: now,
		LastPackets: 1000, RTTSource: "sojourn",
	}
	// sojourn 很低，但 e2e queue = 100ms-130ms = 30ms > 4*target = 20ms。
	// 连续 2 个高延迟窗口后进入 congested 并降速。
	var dec Decision
	for i := 0; i < 2; i++ {
		clk.Advance(250 * time.Millisecond)
		dec = ctrl.Tick(Sample{
			Link: "wan0", At: clk.Now(), CurrentRateBps: 100_000_000,
			BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
			E2EBase: 100 * time.Millisecond, E2EPeak: 130 * time.Millisecond,
			Packets: 1100 + uint64(i)*100,
		})
		if dec.RTTSource != "e2e" {
			t.Fatalf("tick %d rtt_source = %q, want e2e", i, dec.RTTSource)
		}
	}
	if dec.State != StateDrain && dec.State != StateCongested {
		t.Fatalf("e2e high delay not detected: %+v", dec)
	}
	if dec.RateBps >= 100_000_000 {
		t.Fatalf("e2e high delay did not reduce rate: %+v", dec)
	}
	st, _ := ctrl.State("wan0")
	if st.Target != 5*time.Millisecond {
		t.Fatalf("target = %s, want 5ms from e2e base 100ms", st.Target)
	}

	// 下一 tick 只给 sojourn 样本，状态必须回到 rtt_source=sojourn。
	clk.Advance(250 * time.Millisecond)
	dec = ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: dec.RateBps,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
		Packets: 1300,
	})
	if dec.RTTSource != "sojourn" {
		t.Fatalf("rtt_source after e2e loss = %q, want sojourn", dec.RTTSource)
	}
}

func TestDeadzoneStepLimitQuantizationAndFoldback(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	now := clk.Now()
	st := State{RateBps: 100_000_000, LastIncrease: now.Add(-2 * time.Second), LastChange: now}
	if applyTargetRate(&st, 102_000_000, pol, pol.MaxBps, now, rateChangeOpts{}) {
		t.Fatalf("2%% change applied despite 3%% deadzone: %d", st.RateBps)
	}
	if st.RateBps != 100_000_000 {
		t.Fatalf("deadzone changed rate to %d", st.RateBps)
	}
	if !applyTargetRate(&st, 200_000_000, pol, pol.MaxBps, now, rateChangeOpts{}) {
		t.Fatalf("valid increase was skipped")
	}
	if st.RateBps != 125_000_000 {
		t.Fatalf("25%% step cap failed: got %d want 125M", st.RateBps)
	}
	// 增加门控：1s 内不增加。
	st = State{RateBps: 100_000_000, LastIncrease: now, LastChange: now}
	if applyTargetRate(&st, 120_000_000, pol, pol.MaxBps, now.Add(500*time.Millisecond), rateChangeOpts{}) {
		t.Fatalf("increase applied inside 1s gate: %d", st.RateBps)
	}
	// 量化到 1 kbit/s。
	if got := quantizeBps(12_345_678); got != 12_346_000 {
		t.Fatalf("quantizeBps = %d, want 12346000", got)
	}
	if got := clampRate(12_345_678, pol, pol.MaxBps); got != 12_346_000 {
		t.Fatalf("clampRate quantization = %d", got)
	}

	// 连续两次 10s 内降速触发 foldback=true，下一次 probe 步长减半。
	st = State{RateBps: 100_000_000, LastChange: now}
	if !applyTargetRate(&st, 90_000_000, pol, pol.MaxBps, now, rateChangeOpts{}) {
		t.Fatal("first decrease rejected")
	}
	if !applyTargetRate(&st, 80_000_000, pol, pol.MaxBps, now.Add(time.Second), rateChangeOpts{}) {
		t.Fatal("second decrease rejected")
	}
	if !st.Foldback {
		t.Fatalf("foldback not set after two decreases: %+v", st)
	}

	// 通过 Tick 验证 foldback 步长：基础步长 = 80M/32*4 = 10M，减半 5M。
	linkCtrl := New(clk, map[string]Policy{"wan0": pol})
	linkCtrl.states["wan0"] = State{
		Link: "wan0", Mode: pol.Mode, State: StateProbe, RateBps: 80_000_000,
		AppliedRateBps: 80_000_000, LastChange: now, LastIncrease: now.Add(-2 * time.Second),
		ProbeCount: ProbeWindows - 1, LastPackets: 1000, Foldback: true, RTTSource: "sojourn",
	}
	clk.Advance(250 * time.Millisecond)
	dec := linkCtrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 80_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
		Packets: 1100,
	})
	if dec.RateBps != 85_000_000 {
		t.Fatalf("foldback probe rate = %d, want 85M (half step 5M)", dec.RateBps)
	}
	st2, _ := linkCtrl.State("wan0")
	if st2.Foldback {
		t.Fatal("foldback flag should be consumed after one probe")
	}
}

func TestApplyFailureDisablesAfterFive(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	pol := testHybridPolicy()
	pol.InitialBps = 40_000_000
	ctrl := New(clk, map[string]Policy{"wan0": pol})
	clk.Advance(250 * time.Millisecond)
	dec := ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 20_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond,
		Packets: 1000,
	})
	if dec.RateBps != 40_000_000 {
		t.Fatalf("init rate = %d", dec.RateBps)
	}
	// 第一次失败回滚到上一 apply 成功值（初始 CurrentRateBps=20M）。
	if ctrl.RecordApplyFailure("wan0") {
		t.Fatal("disabled too early on first failure")
	}
	st, _ := ctrl.State("wan0")
	if st.RateBps != 20_000_000 || st.ApplyFailures != 1 || st.Disabled {
		t.Fatalf("after first failure state = %+v", st)
	}
	for i := 2; i <= MaxApplyFailures; i++ {
		disabled := ctrl.RecordApplyFailure("wan0")
		if disabled != (i == MaxApplyFailures) {
			t.Fatalf("failure %d disabled=%v", i, disabled)
		}
	}
	st, _ = ctrl.State("wan0")
	if !st.Disabled || st.State != StateFallback || st.ApplyFailures != MaxApplyFailures {
		t.Fatalf("disabled state = %+v", st)
	}
	clk.Advance(250 * time.Millisecond)
	dec = ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 20_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 500 * time.Millisecond,
		Packets: 2000, Drops: 1000,
	})
	if !dec.Disabled || !dec.NoChange || dec.State != StateFallback || dec.RateBps == 0 {
		t.Fatalf("disabled tick = %+v", dec)
	}
}

func TestRecordApplySuccessResetsFailureCount(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	ctrl := New(clk, map[string]Policy{"wan0": testHybridPolicy()})
	clk.Advance(250 * time.Millisecond)
	ctrl.Tick(Sample{
		Link: "wan0", At: clk.Now(), CurrentRateBps: 20_000_000,
		BaseDelay: 20 * time.Millisecond, PeakDelay: 200 * time.Microsecond, Packets: 1000,
	})
	for i := 0; i < 3; i++ {
		ctrl.RecordApplyFailure("wan0")
	}
	ctrl.RecordApplySuccess("wan0")
	st, _ := ctrl.State("wan0")
	if st.ApplyFailures != 0 || st.AppliedRateBps != 20_000_000 {
		t.Fatalf("after success state = %+v", st)
	}
}

func TestPeakCeilingExactRemainder(t *testing.T) {
	// floor(peak * 15 / 16)，不丢失余数。
	cases := []struct{ peak, max, want uint64 }{
		{31, 1000, 29},
		{100_000_000, 1_000_000_000, 93_750_000},
		{1_000, 100, 100},
		{0, 500, 500},
	}
	for _, tc := range cases {
		if got := PeakCeiling(tc.max, tc.peak); got != tc.want {
			t.Fatalf("PeakCeiling(%d,%d)=%d want %d", tc.max, tc.peak, got, tc.want)
		}
	}
}
