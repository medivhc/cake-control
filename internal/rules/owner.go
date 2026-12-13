package rules

import (
	"context"
	"sync"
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

// OwnerCache 是带 TTL/LRU 的归属缓存骨架。
// TODO(W-13): 实现 TTL、容量上限与 TCP/UDP 过期策略。
type OwnerCache struct {
	mu    sync.Mutex
	owner FlowOwner
}

// NewOwnerCache 包装一个 FlowOwner。
func NewOwnerCache(owner FlowOwner) *OwnerCache { return &OwnerCache{owner: owner} }

// Lookup 透传到下游；缓存策略留待 W-13。
func (c *OwnerCache) Lookup(ctx context.Context, flow FlowKey) (Owner, bool, error) {
	if c == nil || c.owner == nil {
		return Owner{}, false, nil
	}
	return c.owner.Lookup(ctx, flow)
}
