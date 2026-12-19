package telemetry

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
)

func ts(min, sec int) time.Time {
	return time.Date(2026, 1, 2, 3, min, sec, 0, time.UTC)
}

func TestPrometheusIncludesBuildInfo(t *testing.T) {
	var buf bytes.Buffer
	New().Prometheus(&buf, "0.1.0", "deadbeef")
	if !strings.Contains(buf.String(), `cake_control_build_info{version="0.1.0",commit="deadbeef"} 1`) {
		t.Fatalf("got:\n%s", buf.String())
	}
}

func TestNewWithOptionsDefaultsAndNormalizes(t *testing.T) {
	c := NewWithOptions(Options{RingCapacity: -1, RollupCapacity: 0, Bucket: -time.Second})
	if c.opts.RingCapacity != DefaultRingCapacity || c.opts.RollupCapacity != DefaultRollupCapacity || c.opts.Bucket != DefaultBucket {
		t.Fatalf("opts = %+v", c.opts)
	}
	c = NewWithOptions(Options{RingCapacity: 2, RollupCapacity: 3, Bucket: time.Second})
	if c.opts.RingCapacity != 2 || c.opts.RollupCapacity != 3 || c.opts.Bucket != time.Second {
		t.Fatalf("opts = %+v", c.opts)
	}
}

func TestEmptyCollector(t *testing.T) {
	c := New()
	if _, ok := c.Latest(); ok {
		t.Fatal("empty collector reported latest")
	}
	if h := c.History(); len(h) != 0 {
		t.Fatalf("history = %d", len(h))
	}
	if r := c.Rollups(); len(r) != 0 {
		t.Fatalf("rollups = %d", len(r))
	}
	if r := c.RollupsWindow(time.Minute); len(r) != 0 {
		t.Fatalf("window rollups = %d", len(r))
	}
	if r := c.Downsample(time.Minute); len(r) != 0 {
		t.Fatalf("downsample = %d", len(r))
	}
	var buf bytes.Buffer
	c.Prometheus(&buf, "v", "c")
	for _, metric := range []string{
		"cake_control_build_info", "cake_control_up 1", "cake_control_db_size_bytes 0",
		"# TYPE cake_control_apply_total counter",
	} {
		if !strings.Contains(buf.String(), metric) {
			t.Fatalf("missing %q in:\n%s", metric, buf.String())
		}
	}
}

func TestObserveRingIsBoundedAndLatestWins(t *testing.T) {
	c := NewWithOptions(Options{RingCapacity: 3})
	c.Observe(dataplane.Snapshot{Name: "tuncake", At: ts(0, 0), Health: dataplane.HealthUnavailable})
	c.Observe(dataplane.Snapshot{Name: "tuncake", At: ts(0, 1), Health: dataplane.HealthDegraded})
	c.Observe(dataplane.Snapshot{Name: "tuncake", At: ts(0, 2), Health: dataplane.HealthHealthy})
	c.Observe(dataplane.Snapshot{Name: "tuncake", At: ts(0, 3), Health: dataplane.HealthHealthy})

	latest, ok := c.Latest()
	if !ok || !latest.At.Equal(ts(0, 3)) {
		t.Fatalf("latest = %+v ok=%v", latest, ok)
	}
	hist := c.History()
	if len(hist) != 3 {
		t.Fatalf("history len = %d", len(hist))
	}
	for i, want := range []time.Time{ts(0, 1), ts(0, 2), ts(0, 3)} {
		if !hist[i].At.Equal(want) {
			t.Fatalf("history[%d].At = %v want %v", i, hist[i].At, want)
		}
	}
	// History 返回副本：修改结果不影响内部 ring。
	hist[1].At = time.Time{}
	if got := c.History()[1].At; !got.Equal(ts(0, 2)) {
		t.Fatalf("history alias mutated: %v", got)
	}
}

func TestObserveRollupDeltasResetAndHealth(t *testing.T) {
	c := NewWithOptions(Options{RollupCapacity: 16, Bucket: time.Minute})
	base := ts(0, 0)
	c.Observe(dataplane.Snapshot{
		Name: "tuncake", At: base, Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"wan0": {RateBps: 1000, Bytes: 100, Packets: 2, Drops: 1, ECNMarks: 3, BaseDelayNS: 10, PeakDelayNS: 50},
			"lan0": {RateBps: 500, Bytes: 40, Packets: 1},
		},
		Tins: []dataplane.TinStats{
			{Tin: 3, Bytes: 30, Packets: 3},
			{Tin: 1, Bytes: 10, Packets: 1, Drops: 1, ECNMarks: 1},
		},
		Capacity: &dataplane.CapacitySample{EstimatedPeakBps: 9000},
	})
	// 同一分钟桶累计；wan0 计数器回退按新代际当前值计增量。
	c.Observe(dataplane.Snapshot{
		Name: "tuncake", At: ts(0, 30), Health: dataplane.HealthDegraded,
		Links: map[string]dataplane.LinkStats{
			"wan0": {RateBps: 1200, Bytes: 150, Packets: 5, Drops: 0, ECNMarks: 4, BaseDelayNS: 11, PeakDelayNS: 40},
			"lan0": {RateBps: 600, Bytes: 70, Packets: 2},
		},
		Tins: []dataplane.TinStats{
			{Tin: 3, Bytes: 35, Packets: 4},
			{Tin: 1, Bytes: 25, Packets: 3, Drops: 0, ECNMarks: 2},
		},
		Capacity: &dataplane.CapacitySample{EstimatedPeakBps: 8000},
	})

	rollups := c.Rollups()
	if len(rollups) != 4 {
		t.Fatalf("rollups len = %d: %+v", len(rollups), rollups)
	}
	byKey := map[string]Rollup{}
	for _, r := range rollups {
		key := r.Link + "/" + strconv.Itoa(r.Tin)
		byKey[key] = r
	}
	wan := byKey["wan0/0"]
	if wan.Bucket != base.Truncate(time.Minute) || wan.Bytes != 150 || wan.Packets != 5 ||
		wan.Drops != 1 || wan.ECNMarks != 4 || wan.Samples != 2 ||
		wan.BaseDelayNS != 11 || wan.PeakDelayNS != 50 || wan.RateBps != 1200 {
		t.Fatalf("wan rollup = %+v", wan)
	}
	lan := byKey["lan0/0"]
	if lan.Bytes != 70 || lan.Packets != 2 || lan.Samples != 2 || lan.RateBps != 600 {
		t.Fatalf("lan rollup = %+v", lan)
	}
	tin1 := byKey["/1"]
	if tin1.Bytes != 25 || tin1.Packets != 3 || tin1.Drops != 1 || tin1.ECNMarks != 2 || tin1.Samples != 2 {
		t.Fatalf("tin1 rollup = %+v", tin1)
	}
	tin3 := byKey["/3"]
	if tin3.Bytes != 35 || tin3.Packets != 4 || tin3.Samples != 2 {
		t.Fatalf("tin3 rollup = %+v", tin3)
	}

	var buf bytes.Buffer
	c.Prometheus(&buf, "v", "c")
	if !strings.Contains(buf.String(), `cake_control_dataplane_up{name="tuncake"} 0`) {
		t.Fatalf("dataplane_up should be 0 for degraded:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), `cake_control_autorate_rate_bps{link="wan0"} 1200`) ||
		!strings.Contains(buf.String(), `cake_control_autorate_peak_bps{link="wan0"} 9000`) ||
		!strings.Contains(buf.String(), `cake_control_autorate_state{link="wan0",state="unknown"} 1`) {
		t.Fatalf("autorate metrics from snapshot missing:\n%s", buf.String())
	}

	// 新的一分钟桶；rollup 数量超界淘汰最旧桶。
	c.Observe(dataplane.Snapshot{
		Name: "tuncake", At: ts(1, 5), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{"wan0": {RateBps: 1300, Bytes: 200, Packets: 7}},
	})
	rollups = c.Rollups()
	if len(rollups) > 16 {
		t.Fatalf("rollups not bounded: %d", len(rollups))
	}
	if rollups[len(rollups)-1].Bucket != ts(1, 5).Truncate(time.Minute) {
		t.Fatalf("new bucket = %v", rollups[len(rollups)-1].Bucket)
	}

	small := NewWithOptions(Options{RollupCapacity: 2})
	small.Observe(dataplane.Snapshot{Name: "d", At: ts(0, 0), Links: map[string]dataplane.LinkStats{"a": {Bytes: 1}}})
	small.Observe(dataplane.Snapshot{Name: "d", At: ts(1, 0), Links: map[string]dataplane.LinkStats{"a": {Bytes: 2}}})
	small.Observe(dataplane.Snapshot{Name: "d", At: ts(2, 0), Links: map[string]dataplane.LinkStats{"a": {Bytes: 4}}})
	rs := small.Rollups()
	if len(rs) != 2 || rs[0].Bucket != ts(1, 0).Truncate(time.Minute) || rs[1].Bucket != ts(2, 0).Truncate(time.Minute) {
		t.Fatalf("bounded rollups = %+v", rs)
	}
	// 淘汰后仍可更新剩余 key（索引已重建）：ts(2,30) 增量 = 7-4 = 3。
	small.Observe(dataplane.Snapshot{Name: "d", At: ts(2, 30), Links: map[string]dataplane.LinkStats{"a": {Bytes: 7}}})
	rs = small.Rollups()
	if len(rs) != 2 || rs[0].Bytes != 1 || rs[1].Bytes != 5 || rs[1].Samples != 2 {
		t.Fatalf("after eviction update = %+v", rs)
	}
}

func TestObserveNilLinksAndUnnamedHealth(t *testing.T) {
	c := NewWithOptions(Options{RollupCapacity: 4})
	c.Observe(dataplane.Snapshot{At: ts(0, 0), Links: nil, Health: dataplane.HealthDegraded})
	if _, ok := c.Latest(); !ok {
		t.Fatal("expected latest")
	}
	if len(c.Rollups()) != 0 {
		t.Fatalf("nil links should not create rollups: %+v", c.Rollups())
	}
	c.Observe(dataplane.Snapshot{Name: "x", At: ts(0, 1), Health: ""})
	var buf bytes.Buffer
	c.Prometheus(&buf, "v", "c")
	if strings.Contains(buf.String(), "cake_control_dataplane_up{") {
		t.Fatalf("health/name should not emit dataplane sample:\n%s", buf.String())
	}
	if len(c.Rollups()) != 0 {
		t.Fatalf("name-less snapshot created rollups: %+v", c.Rollups())
	}
}

func TestRollupsWindow(t *testing.T) {
	c := NewWithOptions(Options{RollupCapacity: 32, Bucket: time.Minute})
	for i := 0; i < 5; i++ {
		c.Observe(dataplane.Snapshot{
			Name: "d", At: ts(i, 10), Health: dataplane.HealthHealthy,
			Links: map[string]dataplane.LinkStats{"a": {Bytes: uint64(i+1) * 10}},
		})
	}
	// 锚点 = 最新快照 ts(4,10)，window=2m → since=ts(2,10)，保留桶 2,3,4 分钟（桶 2:00 >= 2:10? 否）。
	got := c.RollupsWindow(2 * time.Minute)
	for _, r := range got {
		if r.Bucket.Before(ts(2, 10)) {
			t.Fatalf("window included stale bucket %v in %+v", r.Bucket, got)
		}
	}
	if len(got) == 0 || len(got) >= 5 {
		t.Fatalf("window result len = %d: %+v", len(got), got)
	}
	if all := c.RollupsWindow(10 * time.Minute); len(all) != 5 {
		t.Fatalf("large window len = %d", len(all))
	}
	if zero := c.RollupsWindow(0); len(zero) != 5 {
		t.Fatalf("zero window len = %d", len(zero))
	}

	// 零时间戳锚点回退到最后一个桶末尾。
	z := NewWithOptions(Options{RollupCapacity: 8, Bucket: time.Minute})
	z.Observe(dataplane.Snapshot{Links: map[string]dataplane.LinkStats{"a": {Bytes: 1}}})
	z.Observe(dataplane.Snapshot{At: ts(1, 0), Links: map[string]dataplane.LinkStats{"a": {Bytes: 1}}})
	// 手动构造最后桶。
	z.mu.Lock()
	z.last.At = time.Time{}
	z.mu.Unlock()
	if out := z.RollupsWindow(time.Minute); len(out) == 0 {
		t.Fatal("zero anchor should fall back to last bucket")
	}
}

func TestDownsample(t *testing.T) {
	c := NewWithOptions(Options{RollupCapacity: 32, Bucket: time.Minute})
	c.Observe(dataplane.Snapshot{
		Name: "d", At: time.Unix(0, 0).UTC(), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"b": {RateBps: 10, Bytes: 5, Packets: 1, Drops: 1, ECNMarks: 0, BaseDelayNS: 1, PeakDelayNS: 5},
			"a": {RateBps: 20, Bytes: 7, Packets: 2},
		},
		Tins: []dataplane.TinStats{{Tin: 1, Bytes: 3, Packets: 1}},
	})
	c.Observe(dataplane.Snapshot{
		Name: "d", At: time.Unix(60, 0).UTC(), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"b": {RateBps: 11, Bytes: 8, Packets: 2, Drops: 2, ECNMarks: 3, BaseDelayNS: 2, PeakDelayNS: 9},
			"a": {RateBps: 21, Bytes: 9, Packets: 3},
		},
		Tins: []dataplane.TinStats{{Tin: 1, Bytes: 4, Packets: 2}},
	})
	c.Observe(dataplane.Snapshot{
		Name: "d", At: time.Unix(120, 0).UTC(), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"a": {RateBps: 22, Bytes: 1, Packets: 1},
		},
	})
	if raw := c.Downsample(0); len(raw) != len(c.Rollups()) {
		t.Fatalf("raw downsample len = %d", len(raw))
	}
	if neg := c.Downsample(-time.Second); len(neg) != len(c.Rollups()) {
		t.Fatalf("negative downsample len = %d", len(neg))
	}
	ds := c.Downsample(2 * time.Minute)
	if len(ds) != 4 {
		t.Fatalf("downsample len = %d: %+v", len(ds), ds)
	}
	// 排序：(bucket, link, tin)
	if ds[0].Link != "" || ds[0].Tin != 1 || ds[0].Bucket != time.Unix(0, 0).UTC() ||
		ds[1].Link != "a" || ds[1].Bucket != time.Unix(0, 0).UTC() ||
		ds[2].Link != "b" || ds[2].Bucket != time.Unix(0, 0).UTC() ||
		ds[3].Link != "a" || ds[3].Bucket != time.Unix(120, 0).UTC() {
		t.Fatalf("downsample order = %+v", ds)
	}
	if ds[0].Bytes != 4 || ds[0].Packets != 2 || ds[0].Samples != 2 {
		t.Fatalf("tin merged = %+v", ds[0])
	}
	if ds[1].Bytes != 9 || ds[1].Packets != 3 || ds[1].Samples != 2 || ds[1].RateBps != 21 {
		t.Fatalf("a merged = %+v", ds[1])
	}
	if ds[2].Bytes != 8 || ds[2].Packets != 2 || ds[2].Drops != 2 || ds[2].ECNMarks != 3 ||
		ds[2].PeakDelayNS != 9 || ds[2].BaseDelayNS != 2 || ds[2].RateBps != 11 || ds[2].Samples != 2 {
		t.Fatalf("b merged = %+v", ds[2])
	}
	if ds[3].Bucket != time.Unix(120, 0).UTC() || ds[3].Bytes != 1 {
		t.Fatalf("second bucket = %+v", ds[3])
	}
}

func TestObserveEventAggregation(t *testing.T) {
	c := New()
	c.ObserveEvent("", "", ts(0, 0))
	c.ObserveEvent("   ", "  ", ts(0, 1))
	c.ObserveEvent("apply_failed", "warn", ts(0, 5))
	c.ObserveEvent("apply_failed", "warn", ts(0, 3))
	c.ObserveEvent("apply_failed", "warn", ts(0, 6))
	c.ObserveEvent("apply_ok", "info", ts(0, 2))
	got := c.EventCounts()
	if len(got) != 3 {
		t.Fatalf("event counts = %+v", got)
	}
	// 稳定排序 kind asc, severity asc
	if got[0].Kind != "apply_failed" || got[0].Count != 3 || !got[0].LastAt.Equal(ts(0, 6)) {
		t.Fatalf("first = %+v", got[0])
	}
	if got[1].Kind != "apply_ok" || got[2].Kind != "unknown" || got[2].Severity != "info" || got[2].Count != 2 {
		t.Fatalf("events = %+v", got)
	}
	got[0].Count = 99
	if c.EventCounts()[0].Count != 3 {
		t.Fatal("event counts should be copies")
	}
}

func TestRecordApplyHistogram(t *testing.T) {
	c := New()
	c.RecordApply("tuncake", 20*time.Millisecond, "")
	c.RecordApply("tuncake", 2500*time.Millisecond, "rejected")
	c.RecordApply("fwdstack", -time.Second, "ok")
	c.RecordApply("tuncake", 6*time.Second, "ok")
	h := c.applyDuration["tuncake"]
	if h == nil || h.count != 3 {
		t.Fatalf("histogram = %+v", h)
	}
	var buf bytes.Buffer
	c.Prometheus(&buf, "v", "c")
	out := buf.String()
	for _, line := range []string{
		`cake_control_apply_total{name="fwdstack",result="ok"} 1`,
		`cake_control_apply_total{name="tuncake",result="ok"} 2`,
		`cake_control_apply_total{name="tuncake",result="rejected"} 1`,
		`cake_control_apply_duration_seconds_bucket{name="fwdstack",le="0.005"} 1`,
		`cake_control_apply_duration_seconds_bucket{name="tuncake",le="0.005"} 0`,
		`cake_control_apply_duration_seconds_bucket{name="tuncake",le="0.025"} 1`,
		`cake_control_apply_duration_seconds_bucket{name="tuncake",le="5"} 2`,
		`cake_control_apply_duration_seconds_bucket{name="tuncake",le="10"} 3`,
		`cake_control_apply_duration_seconds_bucket{name="tuncake",le="+Inf"} 3`,
		`cake_control_apply_duration_seconds_count{name="tuncake"} 3`,
		`cake_control_apply_duration_seconds_sum{name="fwdstack"} 0`,
	} {
		if !strings.Contains(out, line) {
			t.Fatalf("missing %q in:\n%s", line, out)
		}
	}
}

func TestMetricSettersAndPrometheus(t *testing.T) {
	c := New()
	c.SetGenerations(7, 5)
	c.SetAutorate("", "off", 10, 20)
	c.SetAutorate("wan0", "", 100, 1000)
	c.SetAutorate("wan0", "fallback", 200, 2000)
	c.RecordAutorateChange("wan0", true)
	c.RecordAutorateChange("wan0", false)
	c.RecordAutorateChange("wan0", false)
	c.SetPolicyRules("", 1)
	c.SetPolicyRules("home", 4)
	c.SetOwnerMiss("", 1)
	c.SetOwnerMiss("linux", 5)
	c.SetOwnerMiss("linux", 3) // 回退被忽略
	c.SetOwnerMiss("linux", 8)
	c.SetDNSEntries("", 2)
	c.SetDNSEntries("ads", 9)
	c.RecordAPIRequest("", 200)
	c.RecordAPIRequest("GET", 404)
	c.RecordAPIRequest("POST", 201)
	c.ObserveEvent("evt", "info", ts(0, 0))

	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.SetDBPath(path)

	var buf bytes.Buffer
	c.Prometheus(&buf, `v"1`, `c\1`)
	out := buf.String()
	for _, want := range []string{
		`cake_control_build_info{version="v\"1",commit="c\\1"} 1`,
		`cake_control_up 1`,
		`cake_control_generation{scope="applied"} 5`,
		`cake_control_generation{scope="desired"} 7`,
		`cake_control_autorate_rate_bps{link="wan0"} 200`,
		`cake_control_autorate_peak_bps{link="wan0"} 2000`,
		`cake_control_autorate_state{link="wan0",state="fallback"} 1`,
		`cake_control_autorate_changes_total{link="wan0",direction="down"} 2`,
		`cake_control_autorate_changes_total{link="wan0",direction="up"} 1`,
		`cake_control_policy_rules{policy="home"} 4`,
		`cake_control_owner_miss_total{platform="linux"} 8`,
		`cake_control_dns_entries{set="ads"} 9`,
		`cake_control_dns_entries{set="default"} 2`,
		`cake_control_db_size_bytes 10`,
		`cake_control_api_requests_total{method="GET",code="200"} 1`,
		`cake_control_api_requests_total{method="POST",code="201"} 1`,
		`cake_control_api_requests_total{method="GET",code="404"} 1`,
		`cake_control_events_total{kind="evt",severity="info"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	for _, metric := range []string{
		"cake_control_build_info", "cake_control_up", "cake_control_apply_total",
		"cake_control_apply_duration_seconds", "cake_control_generation",
		"cake_control_autorate_rate_bps", "cake_control_autorate_peak_bps",
		"cake_control_autorate_state", "cake_control_autorate_changes_total",
		"cake_control_policy_rules", "cake_control_owner_miss_total",
		"cake_control_dns_entries", "cake_control_db_size_bytes",
		"cake_control_api_requests_total", "cake_control_events_total",
	} {
		if !strings.Contains(out, "# TYPE "+metric+" ") {
			t.Fatalf("missing TYPE for %s", metric)
		}
	}

	// SetDBSize 优先于 stat，负值钳制为 0。
	c.SetDBSize(42)
	buf.Reset()
	c.Prometheus(&buf, "v", "c")
	if !strings.Contains(buf.String(), "cake_control_db_size_bytes 42") {
		t.Fatalf("SetDBSize not reflected:\n%s", buf.String())
	}
	c.SetDBSize(-5)
	buf.Reset()
	c.Prometheus(&buf, "v", "c")
	if !strings.Contains(buf.String(), "cake_control_db_size_bytes 0") {
		t.Fatalf("negative db size not clamped:\n%s", buf.String())
	}

	// 不存在的路径保持 0。
	c2 := New()
	c2.SetDBPath(filepath.Join(dir, "missing.db"))
	buf.Reset()
	c2.Prometheus(&buf, "v", "c")
	if !strings.Contains(buf.String(), "cake_control_db_size_bytes 0") {
		t.Fatalf("missing db size != 0:\n%s", buf.String())
	}
}

func TestConcurrentUse(t *testing.T) {
	c := NewWithOptions(Options{RingCapacity: 8, RollupCapacity: 64})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				at := ts(i, j%60)
				c.ObserveEvent("evt", "info", at)
				c.RecordApply("tuncake", time.Duration(j)*time.Millisecond, "ok")
				c.RecordAPIRequest("GET", 200)
				c.Observe(dataplane.Snapshot{
					Name: "tuncake", At: at, Health: dataplane.HealthHealthy,
					Links: map[string]dataplane.LinkStats{"wan0": {Bytes: uint64(j + 1), RateBps: 10}},
				})
				c.SetAutorate("wan0", "running", uint64(j), 100)
				c.SetGenerations(uint64(j), uint64(j))
				_, _ = c.Latest()
				_ = c.History()
				_ = c.RollupsWindow(time.Minute)
				_ = c.Downsample(time.Minute)
				_ = c.EventCounts()
				var buf bytes.Buffer
				c.Prometheus(&buf, "v", "c")
			}
		}()
	}
	wg.Wait()
	if len(c.History()) != 8 {
		t.Fatalf("ring len = %d", len(c.History()))
	}
}
