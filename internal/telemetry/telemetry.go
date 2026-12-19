// Package telemetry 聚合数据面快照、生成 Prometheus 文本并做保留/降采样。
//
// W-15 实现：有界 ring buffer、1 分钟 rollup、可配置降采样、事件聚合与
// DESIGN §11.1 的完整指标集。所有时间来自 Snapshot.At 或调用方显式传入，
// 单测可使用固定时间戳/虚拟时钟而不依赖 time.Sleep。
package telemetry

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/medivhc/cake-control/dataplane"
)

const (
	// DefaultRingCapacity 约为 1 分钟 @250ms 快照。
	DefaultRingCapacity = 240
	// DefaultRollupCapacity 约为 24 小时 1 分钟桶。
	DefaultRollupCapacity = 1440
	// DefaultBucket 是默认 rollup 桶宽（DESIGN §11.1/§5.2）。
	DefaultBucket = time.Minute
)

// Options 调整 Collector 的环形缓冲与桶容量；零值使用默认值。
type Options struct {
	RingCapacity   int
	RollupCapacity int
	Bucket         time.Duration
}

// Rollup 是单个桶内链路/tin 的聚合计数。
// Tin==0 且 Link 非空表示链路级；Link=="" 表示全局 tin 级。
type Rollup struct {
	Bucket      time.Time
	Link        string
	Tin         int
	Bytes       uint64
	Packets     uint64
	Drops       uint64
	ECNMarks    uint64
	BaseDelayNS int64
	PeakDelayNS int64
	RateBps     uint64
	Samples     int
}

// EventCount 是按 (kind,severity) 聚合的事件计数。
type EventCount struct {
	Kind     string
	Severity string
	Count    uint64
	LastAt   time.Time
}

type linkCounters struct {
	bytes, packets, drops, ecn uint64
}

type rollupKey struct {
	bucket time.Time
	link   string
	tin    int
}

type eventKey struct {
	kind, severity string
}

type autorateMetric struct {
	state            string
	rateBps, peakBps uint64
}

type applyKey struct {
	name, result string
}

type changeKey struct {
	link, direction string
}

type apiKey struct {
	method, code string
}

type histogram struct {
	bounds  []float64
	buckets []uint64
	count   uint64
	sum     float64
}

var defaultHistogramBounds = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

func newHistogram() *histogram {
	return &histogram{
		bounds:  append([]float64(nil), defaultHistogramBounds...),
		buckets: make([]uint64, len(defaultHistogramBounds)),
	}
}

func (h *histogram) observe(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	h.count++
	h.sum += seconds
	for i, b := range h.bounds {
		if seconds <= b {
			h.buckets[i]++
		}
	}
}

// Collector 保存最近快照、ring、rollup、事件聚合与指标计数。
type Collector struct {
	mu   sync.RWMutex
	opts Options

	ring []dataplane.Snapshot
	last dataplane.Snapshot
	seen bool

	rollups []Rollup
	index   map[rollupKey]int

	lastLinks map[string]linkCounters
	lastTins  map[int]linkCounters

	events map[eventKey]*EventCount

	dataplaneUp     map[string]float64
	applyTotal      map[applyKey]uint64
	applyDuration   map[string]*histogram
	desiredGen      uint64
	appliedGen      uint64
	autorate        map[string]autorateMetric
	autorateChanges map[changeKey]uint64
	policyRules     map[string]int
	ownerMiss       map[string]uint64
	dnsEntries      map[string]int
	apiRequests     map[apiKey]uint64
	dbPath          string
	dbSize          int64
	dbSizeSet       bool
}

// New 创建带默认容量的采集器。
func New() *Collector { return NewWithOptions(Options{}) }

// NewWithOptions 创建采集器；<=0 的容量/桶宽使用默认值。
func NewWithOptions(opts Options) *Collector {
	c := &Collector{}
	c.applyOptions(opts)
	c.initLocked()
	return c
}

func (c *Collector) applyOptions(opts Options) {
	if opts.RingCapacity <= 0 {
		opts.RingCapacity = DefaultRingCapacity
	}
	if opts.RollupCapacity <= 0 {
		opts.RollupCapacity = DefaultRollupCapacity
	}
	if opts.Bucket <= 0 {
		opts.Bucket = DefaultBucket
	}
	c.opts = opts
}

func (c *Collector) initLocked() {
	if c.opts.RingCapacity <= 0 {
		c.applyOptions(c.opts)
	}
	if c.index == nil {
		c.index = make(map[rollupKey]int)
	}
	if c.lastLinks == nil {
		c.lastLinks = make(map[string]linkCounters)
	}
	if c.lastTins == nil {
		c.lastTins = make(map[int]linkCounters)
	}
	if c.events == nil {
		c.events = make(map[eventKey]*EventCount)
	}
	if c.dataplaneUp == nil {
		c.dataplaneUp = make(map[string]float64)
	}
	if c.applyTotal == nil {
		c.applyTotal = make(map[applyKey]uint64)
	}
	if c.applyDuration == nil {
		c.applyDuration = make(map[string]*histogram)
	}
	if c.autorate == nil {
		c.autorate = make(map[string]autorateMetric)
	}
	if c.autorateChanges == nil {
		c.autorateChanges = make(map[changeKey]uint64)
	}
	if c.policyRules == nil {
		c.policyRules = make(map[string]int)
	}
	if c.ownerMiss == nil {
		c.ownerMiss = make(map[string]uint64)
	}
	if c.dnsEntries == nil {
		c.dnsEntries = make(map[string]int)
	}
	if c.apiRequests == nil {
		c.apiRequests = make(map[apiKey]uint64)
	}
}

func counterDelta(cur, prev uint64) uint64 {
	if cur >= prev {
		return cur - prev
	}
	// 数据面重启/代际重置导致计数器回退：把当前值视为新代际的增量。
	return cur
}

// Observe 记录一次快照：写入有界 ring 并更新 1 分钟 rollup。
func (c *Collector) Observe(s dataplane.Snapshot) {
	if s.Links == nil {
		s.Links = map[string]dataplane.LinkStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()

	c.last = s
	c.seen = true
	c.ring = append(c.ring, s)
	if len(c.ring) > c.opts.RingCapacity {
		excess := len(c.ring) - c.opts.RingCapacity
		c.ring = append([]dataplane.Snapshot(nil), c.ring[excess:]...)
	}

	bucket := s.At.Truncate(c.opts.Bucket)

	names := make([]string, 0, len(s.Links))
	for name := range s.Links {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ls := s.Links[name]
		prev := c.lastLinks[name]
		delta := linkCounters{
			bytes:   counterDelta(ls.Bytes, prev.bytes),
			packets: counterDelta(ls.Packets, prev.packets),
			drops:   counterDelta(ls.Drops, prev.drops),
			ecn:     counterDelta(ls.ECNMarks, prev.ecn),
		}
		c.lastLinks[name] = linkCounters{ls.Bytes, ls.Packets, ls.Drops, ls.ECNMarks}
		r := c.rollupForLocked(rollupKey{bucket: bucket, link: name})
		r.Bytes += delta.bytes
		r.Packets += delta.packets
		r.Drops += delta.drops
		r.ECNMarks += delta.ecn
		r.BaseDelayNS = ls.BaseDelayNS
		if ls.PeakDelayNS > r.PeakDelayNS {
			r.PeakDelayNS = ls.PeakDelayNS
		}
		r.RateBps = ls.RateBps
		r.Samples++

		// 快照中的链路速率始终是最新数据面事实；保留已有的状态/峰值。
		am := c.autorate[name]
		am.rateBps = ls.RateBps
		if am.state == "" {
			am.state = "unknown"
		}
		if s.Capacity != nil && s.Capacity.EstimatedPeakBps > am.peakBps {
			am.peakBps = s.Capacity.EstimatedPeakBps
		}
		c.autorate[name] = am
	}

	tins := append([]dataplane.TinStats(nil), s.Tins...)
	sort.Slice(tins, func(i, j int) bool { return tins[i].Tin < tins[j].Tin })
	for _, ts := range tins {
		prev := c.lastTins[ts.Tin]
		delta := linkCounters{
			bytes:   counterDelta(ts.Bytes, prev.bytes),
			packets: counterDelta(ts.Packets, prev.packets),
			drops:   counterDelta(ts.Drops, prev.drops),
			ecn:     counterDelta(ts.ECNMarks, prev.ecn),
		}
		c.lastTins[ts.Tin] = linkCounters{ts.Bytes, ts.Packets, ts.Drops, ts.ECNMarks}
		r := c.rollupForLocked(rollupKey{bucket: bucket, tin: ts.Tin})
		r.Bytes += delta.bytes
		r.Packets += delta.packets
		r.Drops += delta.drops
		r.ECNMarks += delta.ecn
		r.Samples++
	}

	if s.Health != "" {
		up := 0.0
		if s.Health == dataplane.HealthHealthy {
			up = 1
		}
		if s.Name != "" {
			c.dataplaneUp[s.Name] = up
		}
	}
}

func (c *Collector) rollupForLocked(key rollupKey) *Rollup {
	if idx, ok := c.index[key]; ok {
		return &c.rollups[idx]
	}
	c.rollups = append(c.rollups, Rollup{Bucket: key.bucket, Link: key.link, Tin: key.tin})
	idx := len(c.rollups) - 1
	c.index[key] = idx
	for len(c.rollups) > c.opts.RollupCapacity {
		old := c.rollups[0]
		delete(c.index, rollupKey{bucket: old.Bucket, link: old.Link, tin: old.Tin})
		c.rollups = c.rollups[1:]
		c.index = make(map[rollupKey]int, len(c.rollups))
		for i := range c.rollups {
			r := c.rollups[i]
			c.index[rollupKey{bucket: r.Bucket, link: r.Link, tin: r.Tin}] = i
		}
		idx = len(c.rollups) - 1
	}
	return &c.rollups[idx]
}

// Latest 返回最近快照；尚无快照时 ok=false。
func (c *Collector) Latest() (dataplane.Snapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last, c.seen
}

// History 返回 ring 中按时间顺序排列的快照副本。
func (c *Collector) History() []dataplane.Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]dataplane.Snapshot, len(c.ring))
	copy(out, c.ring)
	return out
}

// Rollups 返回所有 rollup 副本（按采集顺序）。
func (c *Collector) Rollups() []Rollup {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Rollup, len(c.rollups))
	copy(out, c.rollups)
	return out
}

// RollupsWindow 返回最近 window 时间范围内（以最新快照为锚点）的 rollup。
func (c *Collector) RollupsWindow(window time.Duration) []Rollup {
	if window <= 0 {
		return c.Rollups()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.rollups) == 0 {
		return nil
	}
	anchor := c.last.At
	if anchor.IsZero() {
		lastBucket := c.rollups[len(c.rollups)-1].Bucket
		anchor = lastBucket.Add(c.opts.Bucket)
	}
	since := anchor.Add(-window)
	out := make([]Rollup, 0, len(c.rollups))
	for _, r := range c.rollups {
		if !r.Bucket.Before(since) {
			out = append(out, r)
		}
	}
	return out
}

// Downsample 把已有 rollup 聚合到更宽的窗口（例如 5m/1h）。
// window<=0 时返回原始 rollup 副本。
func (c *Collector) Downsample(window time.Duration) []Rollup {
	raw := c.Rollups()
	if window <= 0 {
		return raw
	}
	byKey := make(map[rollupKey]*Rollup)
	order := make([]rollupKey, 0)
	for _, r := range raw {
		key := rollupKey{bucket: r.Bucket.Truncate(window), link: r.Link, tin: r.Tin}
		dst, ok := byKey[key]
		if !ok {
			copied := r
			copied.Bucket = key.bucket
			byKey[key] = &copied
			order = append(order, key)
			continue
		}
		dst.Bytes += r.Bytes
		dst.Packets += r.Packets
		dst.Drops += r.Drops
		dst.ECNMarks += r.ECNMarks
		dst.Samples += r.Samples
		if r.PeakDelayNS > dst.PeakDelayNS {
			dst.PeakDelayNS = r.PeakDelayNS
		}
		dst.BaseDelayNS = r.BaseDelayNS
		dst.RateBps = r.RateBps
	}
	out := make([]Rollup, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Bucket.Equal(out[j].Bucket) {
			return out[i].Bucket.Before(out[j].Bucket)
		}
		if out[i].Link != out[j].Link {
			return out[i].Link < out[j].Link
		}
		return out[i].Tin < out[j].Tin
	})
	return out
}

// ObserveEvent 记录一个运行时事件用于聚合计数。
func (c *Collector) ObserveEvent(kind, severity string, at time.Time) {
	if strings.TrimSpace(kind) == "" {
		kind = "unknown"
	}
	if strings.TrimSpace(severity) == "" {
		severity = "info"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	key := eventKey{kind: kind, severity: severity}
	ec := c.events[key]
	if ec == nil {
		ec = &EventCount{Kind: kind, Severity: severity}
		c.events[key] = ec
	}
	ec.Count++
	if at.After(ec.LastAt) || ec.LastAt.IsZero() {
		ec.LastAt = at
	}
}

// EventCounts 返回稳定排序的事件聚合。
func (c *Collector) EventCounts() []EventCount {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]EventCount, 0, len(c.events))
	for _, ec := range c.events {
		out = append(out, *ec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Severity < out[j].Severity
	})
	return out
}

// RecordApply 记录一次数据面 apply 的结果与耗时。
func (c *Collector) RecordApply(name string, d time.Duration, result string) {
	if result == "" {
		result = "ok"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.applyTotal[applyKey{name: name, result: result}]++
	h := c.applyDuration[name]
	if h == nil {
		h = newHistogram()
		c.applyDuration[name] = h
	}
	h.observe(d.Seconds())
}

// SetGenerations 更新 desired/applied 代际指标。
func (c *Collector) SetGenerations(desired, applied uint64) {
	c.mu.Lock()
	c.desiredGen = desired
	c.appliedGen = applied
	c.mu.Unlock()
}

// SetAutorate 更新单链路 autorate 指标。
func (c *Collector) SetAutorate(link, state string, rateBps, peakBps uint64) {
	if link == "" {
		return
	}
	if state == "" {
		state = "unknown"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.autorate[link] = autorateMetric{state: state, rateBps: rateBps, peakBps: peakBps}
}

// RecordAutorateChange 记录 autorate 升速/降速次数。
func (c *Collector) RecordAutorateChange(link string, up bool) {
	dir := "down"
	if up {
		dir = "up"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.autorateChanges[changeKey{link: link, direction: dir}]++
}

// SetPolicyRules 更新指定策略的编译规则数指标。
func (c *Collector) SetPolicyRules(policy string, rules int) {
	if policy == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.policyRules[policy] = rules
}

// SetOwnerMiss 更新平台 owner_miss 累计值。
func (c *Collector) SetOwnerMiss(platform string, total uint64) {
	if platform == "" {
		platform = "unknown"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	if old := c.ownerMiss[platform]; total >= old {
		c.ownerMiss[platform] = total
	}
}

// SetDNSEntries 更新 domain set 的当前条目数。
func (c *Collector) SetDNSEntries(set string, entries int) {
	if set == "" {
		set = "default"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.dnsEntries[set] = entries
}

// RecordAPIRequest 记录一次 HTTP API 请求（method + status code）。
func (c *Collector) RecordAPIRequest(method string, code int) {
	if method == "" {
		method = "GET"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	c.apiRequests[apiKey{method: method, code: strconv.Itoa(code)}]++
}

// SetDBPath 设置用于采集文件大小的 SQLite 路径。
func (c *Collector) SetDBPath(path string) {
	c.mu.Lock()
	c.dbPath = path
	c.mu.Unlock()
}

// SetDBSize 显式设置 DB 大小（字节）；用于测试或自定义存储。
func (c *Collector) SetDBSize(size int64) {
	c.mu.Lock()
	c.dbSize = size
	c.dbSizeSet = true
	c.mu.Unlock()
}

// Prometheus 按 docs/DESIGN.md §11.1 输出全部控制面指标文本。
func (c *Collector) Prometheus(w io.Writer, version, commit string) {
	c.mu.RLock()
	dbPath := c.dbPath
	dbSize, dbSizeSet := c.dbSize, c.dbSizeSet
	desired, applied := c.desiredGen, c.appliedGen
	dataplaneUp := make(map[string]float64, len(c.dataplaneUp))
	for k, v := range c.dataplaneUp {
		dataplaneUp[k] = v
	}
	applyTotal := make(map[applyKey]uint64, len(c.applyTotal))
	for k, v := range c.applyTotal {
		applyTotal[k] = v
	}
	applyDuration := make(map[string]histogram, len(c.applyDuration))
	for k, h := range c.applyDuration {
		copied := *h
		copied.buckets = append([]uint64(nil), h.buckets...)
		applyDuration[k] = copied
	}
	autorate := make(map[string]autorateMetric, len(c.autorate))
	for k, v := range c.autorate {
		autorate[k] = v
	}
	changes := make(map[changeKey]uint64, len(c.autorateChanges))
	for k, v := range c.autorateChanges {
		changes[k] = v
	}
	policyRules := make(map[string]int, len(c.policyRules))
	for k, v := range c.policyRules {
		policyRules[k] = v
	}
	ownerMiss := make(map[string]uint64, len(c.ownerMiss))
	for k, v := range c.ownerMiss {
		ownerMiss[k] = v
	}
	dnsEntries := make(map[string]int, len(c.dnsEntries))
	for k, v := range c.dnsEntries {
		dnsEntries[k] = v
	}
	apiRequests := make(map[apiKey]uint64, len(c.apiRequests))
	for k, v := range c.apiRequests {
		apiRequests[k] = v
	}
	events := make(map[eventKey]uint64, len(c.events))
	for k, ec := range c.events {
		events[k] = ec.Count
	}
	c.mu.RUnlock()

	if !dbSizeSet && dbPath != "" {
		if info, err := os.Stat(dbPath); err == nil {
			dbSize = info.Size()
		}
	}

	fmt.Fprintf(w, "# HELP cake_control_build_info 构建信息。\n")
	fmt.Fprintf(w, "# TYPE cake_control_build_info gauge\n")
	fmt.Fprintf(w, "cake_control_build_info{version=%q,commit=%q} 1\n", version, commit)
	fmt.Fprintf(w, "# HELP cake_control_up 控制面进程是否存活。\n")
	fmt.Fprintf(w, "# TYPE cake_control_up gauge\n")
	fmt.Fprintf(w, "cake_control_up 1\n")

	fmt.Fprintf(w, "# HELP cake_control_dataplane_up 数据面健康状态（1=healthy）。\n")
	fmt.Fprintf(w, "# TYPE cake_control_dataplane_up gauge\n")
	for _, name := range sortedStringKeysF(dataplaneUp) {
		fmt.Fprintf(w, "cake_control_dataplane_up{name=%q} %g\n", name, dataplaneUp[name])
	}

	fmt.Fprintf(w, "# HELP cake_control_apply_total 数据面 apply 次数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_apply_total counter\n")
	for _, k := range sortedApplyKeys(applyTotal) {
		fmt.Fprintf(w, "cake_control_apply_total{name=%q,result=%q} %d\n", k.name, k.result, applyTotal[k])
	}

	fmt.Fprintf(w, "# HELP cake_control_apply_duration_seconds 数据面 apply 耗时。\n")
	fmt.Fprintf(w, "# TYPE cake_control_apply_duration_seconds histogram\n")
	for _, name := range sortedHistogramKeys(applyDuration) {
		h := applyDuration[name]
		for i, b := range h.bounds {
			fmt.Fprintf(w, "cake_control_apply_duration_seconds_bucket{name=%q,le=%q} %d\n",
				name, strconv.FormatFloat(b, 'g', -1, 64), h.buckets[i])
		}
		fmt.Fprintf(w, "cake_control_apply_duration_seconds_bucket{name=%q,le=\"+Inf\"} %d\n", name, h.count)
		fmt.Fprintf(w, "cake_control_apply_duration_seconds_sum{name=%q} %g\n", name, h.sum)
		fmt.Fprintf(w, "cake_control_apply_duration_seconds_count{name=%q} %d\n", name, h.count)
	}

	fmt.Fprintf(w, "# HELP cake_control_generation 控制面代际。\n")
	fmt.Fprintf(w, "# TYPE cake_control_generation gauge\n")
	fmt.Fprintf(w, "cake_control_generation{scope=\"desired\"} %d\n", desired)
	fmt.Fprintf(w, "cake_control_generation{scope=\"applied\"} %d\n", applied)

	fmt.Fprintf(w, "# HELP cake_control_autorate_rate_bps autorate 当前速率。\n")
	fmt.Fprintf(w, "# TYPE cake_control_autorate_rate_bps gauge\n")
	for _, link := range sortedAutorateKeys(autorate) {
		fmt.Fprintf(w, "cake_control_autorate_rate_bps{link=%q} %d\n", link, autorate[link].rateBps)
	}
	fmt.Fprintf(w, "# HELP cake_control_autorate_peak_bps autorate 容量峰值估计。\n")
	fmt.Fprintf(w, "# TYPE cake_control_autorate_peak_bps gauge\n")
	for _, link := range sortedAutorateKeys(autorate) {
		fmt.Fprintf(w, "cake_control_autorate_peak_bps{link=%q} %d\n", link, autorate[link].peakBps)
	}
	fmt.Fprintf(w, "# HELP cake_control_autorate_state autorate 状态机状态。\n")
	fmt.Fprintf(w, "# TYPE cake_control_autorate_state gauge\n")
	for _, link := range sortedAutorateKeys(autorate) {
		fmt.Fprintf(w, "cake_control_autorate_state{link=%q,state=%q} 1\n", link, autorate[link].state)
	}
	fmt.Fprintf(w, "# HELP cake_control_autorate_changes_total autorate 速率变更次数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_autorate_changes_total counter\n")
	for _, k := range sortedChangeKeys(changes) {
		fmt.Fprintf(w, "cake_control_autorate_changes_total{link=%q,direction=%q} %d\n", k.link, k.direction, changes[k])
	}

	fmt.Fprintf(w, "# HELP cake_control_policy_rules 已编译规则数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_policy_rules gauge\n")
	for _, p := range sortedIntKeys(policyRules) {
		fmt.Fprintf(w, "cake_control_policy_rules{policy=%q} %d\n", p, policyRules[p])
	}

	fmt.Fprintf(w, "# HELP cake_control_owner_miss_total FlowOwner 缺失次数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_owner_miss_total counter\n")
	for _, p := range sortedUintKeys(ownerMiss) {
		fmt.Fprintf(w, "cake_control_owner_miss_total{platform=%q} %d\n", p, ownerMiss[p])
	}

	fmt.Fprintf(w, "# HELP cake_control_dns_entries domain set 当前 IP 条目数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_dns_entries gauge\n")
	for _, set := range sortedIntKeys(dnsEntries) {
		fmt.Fprintf(w, "cake_control_dns_entries{set=%q} %d\n", set, dnsEntries[set])
	}

	fmt.Fprintf(w, "# HELP cake_control_db_size_bytes SQLite 数据库文件大小。\n")
	fmt.Fprintf(w, "# TYPE cake_control_db_size_bytes gauge\n")
	if dbSize < 0 {
		dbSize = 0
	}
	fmt.Fprintf(w, "cake_control_db_size_bytes %d\n", dbSize)

	fmt.Fprintf(w, "# HELP cake_control_api_requests_total HTTP API 请求数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_api_requests_total counter\n")
	for _, k := range sortedAPIKeys(apiRequests) {
		fmt.Fprintf(w, "cake_control_api_requests_total{method=%q,code=%q} %d\n", k.method, k.code, apiRequests[k])
	}

	fmt.Fprintf(w, "# HELP cake_control_events_total 运行时事件聚合计数。\n")
	fmt.Fprintf(w, "# TYPE cake_control_events_total counter\n")
	eventKeys := make([]eventKey, 0, len(events))
	for k := range events {
		eventKeys = append(eventKeys, k)
	}
	sort.Slice(eventKeys, func(i, j int) bool {
		if eventKeys[i].kind != eventKeys[j].kind {
			return eventKeys[i].kind < eventKeys[j].kind
		}
		return eventKeys[i].severity < eventKeys[j].severity
	})
	for _, k := range eventKeys {
		fmt.Fprintf(w, "cake_control_events_total{kind=%q,severity=%q} %d\n", k.kind, k.severity, events[k])
	}
}

func sortedStringKeysF(m map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedApplyKeys(m map[applyKey]uint64) []applyKey {
	out := make([]applyKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		return out[i].result < out[j].result
	})
	return out
}

func sortedHistogramKeys(m map[string]histogram) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedAutorateKeys(m map[string]autorateMetric) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedChangeKeys(m map[changeKey]uint64) []changeKey {
	out := make([]changeKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].link != out[j].link {
			return out[i].link < out[j].link
		}
		return out[i].direction < out[j].direction
	})
	return out
}

func sortedIntKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedUintKeys(m map[string]uint64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedAPIKeys(m map[apiKey]uint64) []apiKey {
	out := make([]apiKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].method != out[j].method {
			return out[i].method < out[j].method
		}
		return out[i].code < out[j].code
	})
	return out
}
