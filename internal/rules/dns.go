package rules

import (
	"container/list"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

// DNSObserver 在收到 DNS 应答时观察 qname→IP 映射。
// 见 docs/DESIGN.md §8.3。
type DNSObserver interface {
	Observe(qname string, addrs []netip.Addr, ttl time.Duration)
	Close() error
}

// 域名/IP 生命周期默认值（DESIGN §8.3）。
const (
	DefaultDomainMinTTL      = 30 * time.Second
	DefaultDomainMaxTTL      = time.Hour
	DefaultDomainSetLimit    = 100_000
	DefaultDomainGlobalLimit = 500_000
)

// DomainTableOptions 配置 DomainTable；零值字段使用 DESIGN 默认值。
type DomainTableOptions struct {
	// Clock 可注入 VirtualClock；nil 使用系统时钟。
	Clock clock.Clock
	// MinTTL/MaxTTL 钳制 DNS 应答 TTL，默认 30s/1h。
	MinTTL, MaxTTL time.Duration
	// PerSetLimit/GlobalLimit 是每 set / 全局 IP 条数上限，
	// 默认 100k / 500k；超限按 LRU 淘汰。
	PerSetLimit, GlobalLimit int
	// OnEvict 在 LRU 淘汰时回调（可用于事件/告警）；回调不得反向调用表。
	OnEvict func(DomainEviction)
}

// DomainEviction 描述一次 LRU 淘汰。
type DomainEviction struct {
	Pattern string
	Addr    netip.Addr
	Reason  string
}

// DomainStats 是 DomainTable 的可观测计数。
type DomainStats struct {
	Sets       int
	Entries    int
	Evictions  uint64
	Expired    uint64
	NXDOMAIN   uint64
	TTLClamped uint64
	NoPattern  uint64
	Epoch      uint64
}

// DomainTable 实现 DNSObserver 与 domain→IP 生命周期：
//   - 每个唯一 domain pattern 一个 set；一个 IP 可属于多个 set；
//   - qname 后缀命中所有匹配 pattern；
//   - 应答 TTL 钳制到 [30s, 1h]，NXDOMAIN/空 addrs 清空该 qname 的绑定；
//   - 每 set 100k、全局 500k，超限 LRU 淘汰并告警计数；
//   - 过期条目从内存删除；Epoch 在映射变化时递增，供上层重建规则视图。
type DomainTable struct {
	mu       sync.Mutex
	clk      clock.Clock
	minTTL   time.Duration
	maxTTL   time.Duration
	perSet   int
	global   int
	onEvict  func(DomainEviction)
	patterns []string
	trie     *suffixTrie
	sets     map[string]*domainSet
	byIP     map[netip.Addr]map[string]*domainIPEntry
	globalLR *list.List // back = most recent
	entries  int
	epoch    uint64
	closed   bool
	stats    DomainStats
}

type domainSet struct {
	pattern string
	entries map[netip.Addr]*domainIPEntry
	lru     *list.List // back = most recent
}

type domainIPEntry struct {
	addr       netip.Addr
	set        *domainSet
	qnames     map[string]time.Time // qname -> expiresAt
	expiresAt  time.Time            // max(qnames)
	setElem    *list.Element
	globalElem *list.Element
}

// NewDNSObserver 是 NewDomainTable 的别名，强调 DNSObserver 角色。
func NewDNSObserver(patterns []string, opts DomainTableOptions) *DomainTable {
	return NewDomainTable(patterns, opts)
}

// NewDomainTable 为一组 domain pattern 建立运行时 IP 表。
func NewDomainTable(patterns []string, opts DomainTableOptions) *DomainTable {
	clk := opts.Clock
	if clk == nil {
		clk = clock.New()
	}
	minTTL := opts.MinTTL
	if minTTL <= 0 {
		minTTL = DefaultDomainMinTTL
	}
	maxTTL := opts.MaxTTL
	if maxTTL <= 0 {
		maxTTL = DefaultDomainMaxTTL
	}
	if maxTTL < minTTL {
		maxTTL = minTTL
	}
	perSet := opts.PerSetLimit
	if perSet <= 0 {
		perSet = DefaultDomainSetLimit
	}
	global := opts.GlobalLimit
	if global <= 0 {
		global = DefaultDomainGlobalLimit
	}
	seen := make(map[string]struct{}, len(patterns))
	uniq := make([]string, 0, len(patterns))
	for _, p := range patterns {
		norm, err := NormalizeDomain(p)
		if err != nil {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		uniq = append(uniq, norm)
	}
	sort.Strings(uniq)
	t := &DomainTable{
		clk:      clk,
		minTTL:   minTTL,
		maxTTL:   maxTTL,
		perSet:   perSet,
		global:   global,
		onEvict:  opts.OnEvict,
		patterns: uniq,
		trie:     newSuffixTrie(),
		sets:     make(map[string]*domainSet, len(uniq)),
		byIP:     make(map[netip.Addr]map[string]*domainIPEntry),
		globalLR: list.New(),
	}
	for i, p := range uniq {
		t.sets[p] = &domainSet{pattern: p, entries: make(map[netip.Addr]*domainIPEntry), lru: list.New()}
		_ = t.trie.insert(p, i)
	}
	return t
}

// Observe 实现 DNSObserver。addrs 为空表示 NXDOMAIN：移除该 qname 的 IP 绑定。
func (t *DomainTable) Observe(qname string, addrs []netip.Addr, ttl time.Duration) {
	if t == nil {
		return
	}
	var evicts []DomainEviction
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	norm, err := NormalizeDomain(qname)
	if err != nil {
		t.mu.Unlock()
		return
	}
	matched := t.trie.match(norm)
	if len(matched) == 0 {
		t.stats.NoPattern++
		t.mu.Unlock()
		return
	}
	if ttl < t.minTTL {
		ttl = t.minTTL
		t.stats.TTLClamped++
	}
	if ttl > t.maxTTL {
		ttl = t.maxTTL
		t.stats.TTLClamped++
	}
	now := t.clk.Now()
	expires := now.Add(ttl)
	changed := false
	for _, idx := range matched {
		if idx < 0 || idx >= len(t.patterns) {
			continue
		}
		set := t.sets[t.patterns[idx]]
		if set == nil {
			continue
		}
		if t.purgeSetLocked(set, now) {
			changed = true
		}
		if len(addrs) == 0 {
			t.stats.NXDOMAIN++
			if t.removeQNameLocked(set, norm) {
				changed = true
			}
			continue
		}
		clean := make([]netip.Addr, 0, len(addrs))
		seen := make(map[netip.Addr]struct{}, len(addrs))
		for _, a := range addrs {
			a = normalizeAddr(a)
			if !a.IsValid() {
				continue
			}
			if _, dup := seen[a]; dup {
				continue
			}
			seen[a] = struct{}{}
			clean = append(clean, a)
		}
		if len(clean) == 0 {
			t.stats.NXDOMAIN++
			if t.removeQNameLocked(set, norm) {
				changed = true
			}
			continue
		}
		// 同一 qname 的应答是替换语义：移除本次未返回的旧绑定。
		for addr, ent := range set.entries {
			if _, has := ent.qnames[norm]; !has {
				continue
			}
			if _, keep := seen[addr]; keep {
				continue
			}
			if !t.removeQNameFromEntryLocked(ent, norm) {
				t.removeEntryLocked(ent)
			}
			changed = true
		}
		for _, addr := range clean {
			ent := set.entries[addr]
			if ent == nil {
				ent = &domainIPEntry{
					addr:   addr,
					set:    set,
					qnames: make(map[string]time.Time, 1),
				}
				set.entries[addr] = ent
				ent.setElem = set.lru.PushBack(ent)
				ent.globalElem = t.globalLR.PushBack(ent)
				t.entries++
				m := t.byIP[addr]
				if m == nil {
					m = make(map[string]*domainIPEntry, 1)
					t.byIP[addr] = m
				}
				m[set.pattern] = ent
				changed = true
			} else {
				set.lru.MoveToBack(ent.setElem)
				t.globalLR.MoveToBack(ent.globalElem)
			}
			if old, ok := ent.qnames[norm]; !ok || !old.Equal(expires) {
				changed = true
			}
			ent.qnames[norm] = expires
			ent.recomputeExpiry()
		}
		evicts = append(evicts, t.enforceLimitsLocked(set)...)
	}
	if changed {
		t.epoch++
	}
	t.stats.Epoch = t.epoch
	cb := t.onEvict
	t.mu.Unlock()
	if cb != nil {
		for _, ev := range evicts {
			cb(ev)
		}
	}
}

// PatternsForIP 返回包含该 IP（未过期）的 domain pattern 列表（排序）。
// 访问会更新 LRU。
func (t *DomainTable) PatternsForIP(addr netip.Addr) []string {
	if t == nil {
		return nil
	}
	addr = normalizeAddr(addr)
	if !addr.IsValid() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	now := t.clk.Now()
	m := t.byIP[addr]
	if len(m) == 0 {
		return nil
	}
	patterns := make([]string, 0, len(m))
	changed := false
	for pattern, ent := range m {
		if !ent.pruneExpired(now) {
			t.stats.Expired++
			t.removeEntryLocked(ent)
			changed = true
			continue
		}
		ent.set.lru.MoveToBack(ent.setElem)
		t.globalLR.MoveToBack(ent.globalElem)
		patterns = append(patterns, pattern)
	}
	if changed {
		t.epoch++
		t.stats.Epoch = t.epoch
	}
	sort.Strings(patterns)
	return patterns
}

// ContainsIP 报告指定 pattern 的 set 是否包含未过期的 addr。
func (t *DomainTable) ContainsIP(pattern string, addr netip.Addr) bool {
	if t == nil {
		return false
	}
	norm, err := NormalizeDomain(pattern)
	if err != nil {
		return false
	}
	addr = normalizeAddr(addr)
	if !addr.IsValid() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	set := t.sets[norm]
	if set == nil {
		return false
	}
	ent := set.entries[addr]
	if ent == nil {
		return false
	}
	now := t.clk.Now()
	if !ent.pruneExpired(now) {
		t.stats.Expired++
		t.removeEntryLocked(ent)
		t.epoch++
		t.stats.Epoch = t.epoch
		return false
	}
	ent.set.lru.MoveToBack(ent.setElem)
	t.globalLR.MoveToBack(ent.globalElem)
	return true
}

// IPs 返回某个 pattern set 中未过期的 IP（排序）。
func (t *DomainTable) IPs(pattern string) []netip.Addr {
	if t == nil {
		return nil
	}
	norm, err := NormalizeDomain(pattern)
	if err != nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	set := t.sets[norm]
	if set == nil {
		return nil
	}
	if t.purgeSetLocked(set, t.clk.Now()) {
		t.epoch++
		t.stats.Epoch = t.epoch
	}
	out := make([]netip.Addr, 0, len(set.entries))
	for addr := range set.entries {
		out = append(out, addr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Compare(out[j]) < 0 })
	return out
}

// PurgeExpired 主动清理所有过期绑定，返回被移除的条目数。
func (t *DomainTable) PurgeExpired() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0
	}
	before := t.entries
	now := t.clk.Now()
	changed := false
	for _, set := range t.sets {
		if t.purgeSetLocked(set, now) {
			changed = true
		}
	}
	if changed {
		t.epoch++
		t.stats.Epoch = t.epoch
	}
	return before - t.entries
}

// Epoch 返回映射变更计数（rules_epoch 的领域部分）。
func (t *DomainTable) Epoch() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.epoch
}

// Len 返回当前未清理的 IP 条目总数。
func (t *DomainTable) Len() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.entries
}

// SetLen 返回某个 pattern set 的条目数。
func (t *DomainTable) SetLen(pattern string) int {
	if t == nil {
		return 0
	}
	norm, err := NormalizeDomain(pattern)
	if err != nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if set := t.sets[norm]; set != nil {
		return len(set.entries)
	}
	return 0
}

// Stats 返回计数快照。
func (t *DomainTable) Stats() DomainStats {
	if t == nil {
		return DomainStats{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stats
	st.Sets = len(t.sets)
	st.Entries = t.entries
	st.Epoch = t.epoch
	return st
}

// Close 实现 DNSObserver；之后 Observe/Purge 不再修改表。
func (t *DomainTable) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	t.sets = make(map[string]*domainSet)
	t.byIP = make(map[netip.Addr]map[string]*domainIPEntry)
	t.globalLR.Init()
	t.entries = 0
	t.epoch++
	t.stats = DomainStats{Sets: 0, Entries: 0, Epoch: t.epoch}
	return nil
}

// DomainRecord 是用于冷启动持久化的单条 qname→IP 绑定。
type DomainRecord struct {
	Pattern   string
	Addr      netip.Addr
	QName     string
	ExpiresAt time.Time
}

// Export 返回未过期的绑定快照，供持久化/诊断使用。
func (t *DomainTable) Export() []DomainRecord {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	now := t.clk.Now()
	var out []DomainRecord
	for _, set := range t.sets {
		for _, ent := range set.entries {
			for qname, exp := range ent.qnames {
				if now.Before(exp) {
					out = append(out, DomainRecord{Pattern: set.pattern, Addr: ent.addr, QName: qname, ExpiresAt: exp})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pattern != out[j].Pattern {
			return out[i].Pattern < out[j].Pattern
		}
		if c := out[i].Addr.Compare(out[j].Addr); c != 0 {
			return c < 0
		}
		if out[i].QName != out[j].QName {
			return out[i].QName < out[j].QName
		}
		return out[i].ExpiresAt.Before(out[j].ExpiresAt)
	})
	return out
}

// Load 把冷启动记录（仍在有效期内的）载入表；不重新应用 TTL 下限，
// 因为记录保存的是绝对过期时间。返回载入条数。
func (t *DomainTable) Load(records []DomainRecord) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0
	}
	now := t.clk.Now()
	loaded := 0
	for _, rec := range records {
		if !now.Before(rec.ExpiresAt) {
			continue
		}
		pattern, err := NormalizeDomain(rec.Pattern)
		if err != nil {
			continue
		}
		set := t.sets[pattern]
		if set == nil {
			continue
		}
		qname, err := NormalizeDomain(rec.QName)
		if err != nil {
			continue
		}
		addr := normalizeAddr(rec.Addr)
		if !addr.IsValid() {
			continue
		}
		ent := set.entries[addr]
		if ent == nil {
			ent = &domainIPEntry{addr: addr, set: set, qnames: make(map[string]time.Time, 1)}
			set.entries[addr] = ent
			ent.setElem = set.lru.PushBack(ent)
			ent.globalElem = t.globalLR.PushBack(ent)
			t.entries++
			m := t.byIP[addr]
			if m == nil {
				m = make(map[string]*domainIPEntry, 1)
				t.byIP[addr] = m
			}
			m[pattern] = ent
		}
		if old, ok := ent.qnames[qname]; !ok || rec.ExpiresAt.After(old) {
			ent.qnames[qname] = rec.ExpiresAt
		}
		ent.recomputeExpiry()
		set.lru.MoveToBack(ent.setElem)
		t.globalLR.MoveToBack(ent.globalElem)
		loaded++
	}
	if loaded > 0 {
		t.epoch++
		t.stats.Epoch = t.epoch
	}
	for _, set := range t.sets {
		t.enforceLimitsLocked(set)
	}
	return loaded
}

func normalizeAddr(a netip.Addr) netip.Addr {
	if !a.IsValid() {
		return netip.Addr{}
	}
	if a.Is4In6() {
		a = a.Unmap()
	}
	return a
}

func (e *domainIPEntry) recomputeExpiry() {
	var max time.Time
	for _, exp := range e.qnames {
		if exp.After(max) {
			max = exp
		}
	}
	e.expiresAt = max
}

// pruneExpired 清理 qname 级过期绑定；返回条目是否仍有有效绑定。
func (e *domainIPEntry) pruneExpired(now time.Time) bool {
	for q, exp := range e.qnames {
		if !now.Before(exp) {
			delete(e.qnames, q)
		}
	}
	if len(e.qnames) == 0 {
		e.expiresAt = time.Time{}
		return false
	}
	e.recomputeExpiry()
	return true
}

func (t *DomainTable) removeQNameLocked(set *domainSet, qname string) bool {
	changed := false
	for _, ent := range set.entries {
		if _, ok := ent.qnames[qname]; !ok {
			continue
		}
		if !t.removeQNameFromEntryLocked(ent, qname) {
			t.removeEntryLocked(ent)
		}
		changed = true
	}
	return changed
}

// removeQNameFromEntryLocked 删除单个 qname 绑定；返回条目是否保留。
func (t *DomainTable) removeQNameFromEntryLocked(ent *domainIPEntry, qname string) bool {
	if len(ent.qnames) <= 1 {
		delete(ent.qnames, qname)
		ent.expiresAt = time.Time{}
		return false
	}
	delete(ent.qnames, qname)
	ent.recomputeExpiry()
	return true
}

func (t *DomainTable) removeEntryLocked(ent *domainIPEntry) {
	if ent == nil || ent.set == nil {
		return
	}
	set := ent.set
	if _, ok := set.entries[ent.addr]; !ok {
		return
	}
	delete(set.entries, ent.addr)
	if ent.setElem != nil {
		set.lru.Remove(ent.setElem)
		ent.setElem = nil
	}
	if ent.globalElem != nil {
		t.globalLR.Remove(ent.globalElem)
		ent.globalElem = nil
	}
	if m := t.byIP[ent.addr]; m != nil {
		delete(m, set.pattern)
		if len(m) == 0 {
			delete(t.byIP, ent.addr)
		}
	}
	if t.entries > 0 {
		t.entries--
	}
}

func (t *DomainTable) purgeSetLocked(set *domainSet, now time.Time) bool {
	changed := false
	for _, ent := range set.entries {
		if !ent.pruneExpired(now) {
			t.stats.Expired++
			t.removeEntryLocked(ent)
			changed = true
		}
	}
	return changed
}

func (t *DomainTable) enforceLimitsLocked(set *domainSet) []DomainEviction {
	var out []DomainEviction
	for len(set.entries) > t.perSet {
		front := set.lru.Front()
		if front == nil {
			break
		}
		ent := front.Value.(*domainIPEntry)
		out = append(out, DomainEviction{Pattern: set.pattern, Addr: ent.addr, Reason: "set_limit"})
		t.stats.Evictions++
		t.removeEntryLocked(ent)
	}
	for t.entries > t.global {
		front := t.globalLR.Front()
		if front == nil {
			break
		}
		ent := front.Value.(*domainIPEntry)
		out = append(out, DomainEviction{Pattern: ent.set.pattern, Addr: ent.addr, Reason: "global_limit"})
		t.stats.Evictions++
		t.removeEntryLocked(ent)
	}
	return out
}

// HostMatchesDomains 检查 hostname 是否被 domains 中任一条后缀匹配。
// 便于上层在等待 DNS 解析时复用统一 IDNA/后缀语义。
func HostMatchesDomains(hostname string, domains []string) bool {
	norm, err := NormalizeDomain(hostname)
	if err != nil {
		return false
	}
	for _, d := range domains {
		p, err := NormalizeDomain(d)
		if err != nil {
			continue
		}
		if norm == p || strings.HasSuffix(norm, "."+p) {
			return true
		}
	}
	return false
}
