package rules

import (
	"net/netip"
	"time"
)

// DNSObserver 在收到 DNS 应答时观察 qname→IP 映射。
// 见 docs/DESIGN.md §8.3。
type DNSObserver interface {
	Observe(qname string, addrs []netip.Addr, ttl time.Duration)
	Close() error
}
