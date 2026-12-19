package rules

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

// FlowKey 是 FlowOwner 的缓存键。
type FlowKey struct {
	Proto        uint8
	Src, Dst     string
	SPort, DPort uint16
}

// Owner 是应用归属查询结果。
type Owner struct {
	UID     uint32
	PID     uint32
	Package string
	Source  string
}

// FlowOwner 由平台适配器实现；found=false 表示不支持或查不到。
// 见 docs/DESIGN.md §8.2。
type FlowOwner interface {
	Lookup(ctx context.Context, flow FlowKey) (Owner, bool, error)
}

// OwnerCache 默认参数（DESIGN §8.2）。
const (
	DefaultOwnerCacheCapacity = 65536
	DefaultOwnerTCPTTL        = 10 * time.Second
	DefaultOwnerUDPTTL        = 30 * time.Second
)

// OwnerCacheOptions 配置归属缓存；零值字段使用 DESIGN 默认值。
type OwnerCacheOptions struct {
	// Capacity 是缓存条目上限，默认 65536。
	Capacity int
	// TTL 是同时覆盖 TCP/UDP 的 TTL（仅当对应协议 TTL 未设置时生效）。
	TTL time.Duration
	// TCPTTL 是 TCP 条目 TTL，默认 10s。
	TCPTTL time.Duration
	// UDPTTL 是 UDP 条目 TTL（idle timeout），默认 30s。
	UDPTTL time.Duration
	// Clock 可注入 VirtualClock；nil 使用系统时钟。
	Clock clock.Clock
}

// OwnerCache 是带 TTL/LRU 的归属缓存。
// 见 docs/DESIGN.md §8.2：TCP 默认 10s、UDP idle 30s，容量默认 64k，
// 查不到/平台不支持时返回 found=false，由上层计数 owner_miss。
type OwnerCache struct {
	mu        sync.Mutex
	owner     FlowOwner
	clk       clock.Clock
	capacity  int
	tcpTTL    time.Duration
	udpTTL    time.Duration
	entries   map[FlowKey]*ownerCacheEntry
	lru       *list.List // front = least recently used, back = most recent
	misses    uint64     // cache misses / downstream lookups
	lookups   uint64
	ownerMiss uint64 // found=false or unavailable platform
	hits      uint64
	errors    uint64
	evicts    uint64
	closed    bool
}

type ownerCacheEntry struct {
	key       FlowKey
	owner     Owner
	found     bool
	expiresAt time.Time
	elem      *list.Element
}

// NewOwnerCache 包装一个 FlowOwner，使用默认容量/TTL 与系统时钟。
func NewOwnerCache(owner FlowOwner) *OwnerCache {
	return NewOwnerCacheWithOptions(owner, OwnerCacheOptions{})
}

// NewOwnerCacheWithOptions 包装一个 FlowOwner 并显式配置时钟/容量/TTL。
func NewOwnerCacheWithOptions(owner FlowOwner, opts OwnerCacheOptions) *OwnerCache {
	clk := opts.Clock
	if clk == nil {
		clk = clock.New()
	}
	capacity := opts.Capacity
	if capacity <= 0 {
		capacity = DefaultOwnerCacheCapacity
	}
	tcpTTL := opts.TCPTTL
	if tcpTTL <= 0 {
		if opts.TTL > 0 {
			tcpTTL = opts.TTL
		} else {
			tcpTTL = DefaultOwnerTCPTTL
		}
	}
	udpTTL := opts.UDPTTL
	if udpTTL <= 0 {
		if opts.TTL > 0 {
			udpTTL = opts.TTL
		} else {
			udpTTL = DefaultOwnerUDPTTL
		}
	}
	return &OwnerCache{
		owner:    owner,
		clk:      clk,
		capacity: capacity,
		tcpTTL:   tcpTTL,
		udpTTL:   udpTTL,
		entries:  make(map[FlowKey]*ownerCacheEntry),
		lru:      list.New(),
	}
}

func (c *OwnerCache) ttlFor(flow FlowKey) time.Duration {
	// IPPROTO_UDP = 17；其余（TCP/ICMP/未知）按较短的 TCP 默认处理。
	if flow.Proto == 17 {
		return c.udpTTL
	}
	return c.tcpTTL
}

// Lookup 返回缓存归属；未命中时调用下游并缓存成功结果（含负结果）。
// 下游返回 error 时不缓存并原样返回。底层缺失或 found=false 计入 misses。
func (c *OwnerCache) Lookup(ctx context.Context, flow FlowKey) (Owner, bool, error) {
	if c == nil {
		return Owner{}, false, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return Owner{}, false, nil
	}
	c.lookups++
	now := c.clk.Now()
	if ent, ok := c.entries[flow]; ok {
		if now.Before(ent.expiresAt) {
			c.lru.MoveToBack(ent.elem)
			o, found := ent.owner, ent.found
			c.hits++
			if !found {
				c.ownerMiss++
			}
			c.mu.Unlock()
			return o, found, nil
		}
		c.removeLocked(ent)
	}
	c.misses++
	owner := c.owner
	c.mu.Unlock()

	if owner == nil {
		c.mu.Lock()
		c.ownerMiss++
		c.mu.Unlock()
		return Owner{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	got, found, err := owner.Lookup(ctx, flow)
	if err != nil {
		c.mu.Lock()
		c.errors++
		c.ownerMiss++
		c.mu.Unlock()
		return Owner{}, false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now = c.clk.Now()
	expires := now.Add(c.ttlFor(flow))
	if ent, ok := c.entries[flow]; ok {
		ent.owner = got
		ent.found = found
		ent.expiresAt = expires
		c.lru.MoveToBack(ent.elem)
	} else if !c.closed {
		ent := &ownerCacheEntry{key: flow, owner: got, found: found, expiresAt: expires}
		ent.elem = c.lru.PushBack(ent)
		c.entries[flow] = ent
		for len(c.entries) > c.capacity {
			c.evictLocked()
		}
	}
	if !found {
		c.ownerMiss++
	}
	return got, found, nil
}

// Invalidate 删除单个流的缓存条目（例如 TCP FIN/RST 后或平台归属失效）。
func (c *OwnerCache) Invalidate(flow FlowKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.entries[flow]; ok {
		c.removeLocked(ent)
	}
}

// PurgeExpired 清理已过期条目并返回清理数量。
func (c *OwnerCache) PurgeExpired() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clk.Now()
	n := 0
	for _, ent := range c.entries {
		if !now.Before(ent.expiresAt) {
			c.removeLocked(ent)
			n++
		}
	}
	return n
}

// Close 清空缓存并拒绝后续写入（Lookup 返回 found=false）。
func (c *OwnerCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.entries = make(map[FlowKey]*ownerCacheEntry)
	c.lru.Init()
	return nil
}

// Len 返回当前缓存条目数。
func (c *OwnerCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Capacity 返回缓存容量上限。
func (c *OwnerCache) Capacity() int {
	if c == nil {
		return 0
	}
	return c.capacity
}

// OwnerCacheStats 是缓存可观测计数。
type OwnerCacheStats struct {
	Entries   int
	Capacity  int
	Lookups   uint64
	Hits      uint64 // valid cache hits
	Misses    uint64 // expired/missing entries requiring downstream lookup
	OwnerMiss uint64 // found=false / unavailable owner / downstream error
	Errors    uint64
	Evicts    uint64
}

// Stats 返回缓存计数快照。
func (c *OwnerCache) Stats() OwnerCacheStats {
	if c == nil {
		return OwnerCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return OwnerCacheStats{
		Entries: len(c.entries), Capacity: c.capacity,
		Lookups: c.lookups, Hits: c.hits, Misses: c.misses,
		OwnerMiss: c.ownerMiss, Errors: c.errors, Evicts: c.evicts,
	}
}

func (c *OwnerCache) removeLocked(ent *ownerCacheEntry) {
	delete(c.entries, ent.key)
	if ent.elem != nil {
		c.lru.Remove(ent.elem)
		ent.elem = nil
	}
}

func (c *OwnerCache) evictLocked() {
	front := c.lru.Front()
	if front == nil {
		return
	}
	ent := front.Value.(*ownerCacheEntry)
	c.removeLocked(ent)
	c.evicts++
}
