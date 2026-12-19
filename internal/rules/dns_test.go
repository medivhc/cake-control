package rules

import (
	"net/netip"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

func TestDomainTableLifecycleTTLNXDOMAINAndMultiSet(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(1_700_000_000, 0).UTC())
	patterns := []string{"example.com", "a.example.com", "other.example"}
	dt := NewDomainTable(patterns, DomainTableOptions{Clock: clk})
	defer dt.Close()
	ip1 := netip.MustParseAddr("203.0.113.1")
	ip2 := netip.MustParseAddr("203.0.113.2")

	// TTL below 30s is clamped to 30s; qname a.example.com hits both suffix sets.
	dt.Observe("A.Example.COM.", []netip.Addr{ip1}, 5*time.Second)
	if st := dt.Stats(); st.TTLClamped != 1 {
		t.Fatalf("ttl clamped = %d, want 1", st.TTLClamped)
	}
	got := dt.PatternsForIP(ip1)
	if len(got) != 2 || got[0] != "a.example.com" || got[1] != "example.com" {
		t.Fatalf("patterns for ip = %v", got)
	}
	if !dt.ContainsIP("example.com", ip1) || !dt.ContainsIP("a.example.com", ip1) || dt.ContainsIP("other.example", ip1) {
		t.Fatal("ContainsIP mismatch")
	}
	if ips := dt.IPs("example.com"); len(ips) != 1 || ips[0] != ip1 {
		t.Fatalf("IPs = %v", ips)
	}

	// Replacement semantics: same qname new address removes old binding.
	dt.Observe("a.example.com", []netip.Addr{ip2}, 30*time.Second)
	if dt.ContainsIP("example.com", ip1) {
		t.Fatal("old qname binding was not replaced")
	}
	if !dt.ContainsIP("example.com", ip2) {
		t.Fatal("new binding missing")
	}
	// NXDOMAIN removes the qname binding.
	dt.Observe("a.example.com", nil, 30*time.Second)
	if len(dt.PatternsForIP(ip2)) != 0 {
		t.Fatal("NXDOMAIN did not clear binding")
	}

	// Multiple qnames share an IP; NXDOMAIN for one keeps the other.
	dt.Observe("a.example.com", []netip.Addr{ip1}, 30*time.Second)
	dt.Observe("b.a.example.com", []netip.Addr{ip1}, 30*time.Second)
	dt.Observe("a.example.com", nil, 30*time.Second)
	if got := dt.PatternsForIP(ip1); len(got) != 2 || got[0] != "a.example.com" || got[1] != "example.com" {
		// b.a.example.com still binds the IP in both matching sets.
		t.Fatalf("shared IP after NXDOMAIN = %v", got)
	}
	dt.Observe("b.a.example.com", nil, 30*time.Second)
	if len(dt.PatternsForIP(ip1)) != 0 {
		t.Fatal("shared IP survived all NXDOMAINs")
	}

	// Min TTL expiry at exactly 30s.
	dt.Observe("b.example.com", []netip.Addr{ip1}, 30*time.Second)
	epoch := dt.Epoch()
	clk.Advance(29 * time.Second)
	if len(dt.PatternsForIP(ip1)) == 0 {
		t.Fatal("entry expired before 30s")
	}
	clk.Advance(time.Second)
	if len(dt.PatternsForIP(ip1)) != 0 {
		t.Fatal("entry did not expire at 30s")
	}
	if dt.Epoch() <= epoch {
		t.Fatal("epoch did not advance on expiry")
	}

	// Max TTL clamp to 1h.
	dt.Observe("c.example.com", []netip.Addr{ip2}, 2*time.Hour)
	clk.Advance(59 * time.Minute)
	if !dt.ContainsIP("example.com", ip2) {
		t.Fatal("entry expired before 1h")
	}
	clk.Advance(time.Minute)
	if dt.ContainsIP("example.com", ip2) {
		t.Fatal("entry did not expire at 1h")
	}
	if st := dt.Stats(); st.TTLClamped != 2 {
		t.Fatalf("ttl clamped = %d, want 2 (5s,2h)", st.TTLClamped)
	}
}

func TestDomainTableLimitsLRUColdStartAndClose(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	var evictions []DomainEviction
	dt := NewDomainTable([]string{"example.com", "other.example"}, DomainTableOptions{
		Clock: clk, PerSetLimit: 2, GlobalLimit: 3,
		OnEvict: func(e DomainEviction) { evictions = append(evictions, e) },
	})
	ip := func(last byte) netip.Addr { return netip.MustParseAddr("198.51.100." + string(rune('0'+last))) }

	dt.Observe("1.example.com", []netip.Addr{ip(1)}, 30*time.Second)
	dt.Observe("2.example.com", []netip.Addr{ip(2)}, 30*time.Second)
	// Make ip1 MRU, so ip2 is evicted when ip3 is inserted.
	if len(dt.PatternsForIP(ip(1))) == 0 {
		t.Fatal("ip1 missing before eviction")
	}
	dt.Observe("3.example.com", []netip.Addr{ip(3)}, 30*time.Second)
	if dt.ContainsIP("example.com", ip(2)) {
		t.Fatal("LRU ip2 was not evicted")
	}
	if !dt.ContainsIP("example.com", ip(1)) || !dt.ContainsIP("example.com", ip(3)) {
		t.Fatal("MRU entries missing after eviction")
	}
	if len(evictions) != 1 || evictions[0].Reason != "set_limit" || evictions[0].Addr != ip(2) {
		t.Fatalf("evictions = %+v", evictions)
	}

	// Global limit 3 across sets.
	dt.Observe("x.other.example", []netip.Addr{ip(4)}, 30*time.Second)
	dt.Observe("y.other.example", []netip.Addr{ip(5)}, 30*time.Second)
	if dt.Len() > 3 {
		t.Fatalf("global len = %d, want <=3", dt.Len())
	}
	if st := dt.Stats(); st.Evictions < 2 {
		t.Fatalf("stats evictions = %d", st.Evictions)
	}

	// Export/Load cold start keeps absolute expiry.
	recs := dt.Export()
	if len(recs) == 0 {
		t.Fatal("export empty")
	}
	dt2 := NewDomainTable([]string{"example.com", "other.example"}, DomainTableOptions{Clock: clk})
	if n := dt2.Load(recs); n != len(recs) {
		t.Fatalf("loaded = %d, want %d", n, len(recs))
	}
	if dt2.Len() == 0 {
		t.Fatal("loaded table empty")
	}
	clk.Advance(31 * time.Second)
	if n := dt2.PurgeExpired(); n != len(recs) {
		t.Fatalf("purged = %d, want %d", n, len(recs))
	}
	if dt2.Len() != 0 {
		t.Fatal("loaded entries survived expiry")
	}
	if err := dt2.Close(); err != nil {
		t.Fatal(err)
	}
	dt2.Observe("a.example.com", []netip.Addr{ip(1)}, 30*time.Second)
	if dt2.Len() != 0 {
		t.Fatal("closed table accepted observe")
	}
}
