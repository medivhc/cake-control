package rules

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/clock"
)

type fakeFlowOwner struct {
	calls map[FlowKey]int
	fn    func(ctx context.Context, flow FlowKey) (Owner, bool, error)
}

func (f *fakeFlowOwner) Lookup(ctx context.Context, flow FlowKey) (Owner, bool, error) {
	if f.calls == nil {
		f.calls = make(map[FlowKey]int)
	}
	f.calls[flow]++
	if f.fn != nil {
		return f.fn(ctx, flow)
	}
	return Owner{Package: "app", Source: "package"}, true, nil
}

func flowKey(port uint16) FlowKey {
	return FlowKey{Proto: 6, Src: "10.0.0.1", Dst: "10.0.0.2", SPort: 1234, DPort: port}
}

func TestOwnerCacheTTLByProtocol(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(100, 0).UTC())
	fo := &fakeFlowOwner{}
	c := NewOwnerCacheWithOptions(fo, OwnerCacheOptions{Clock: clk})
	tcp := FlowKey{Proto: 6, Src: "a", Dst: "b", SPort: 1, DPort: 2}
	udp := FlowKey{Proto: 17, Src: "a", Dst: "b", SPort: 1, DPort: 2}

	for i := 0; i < 2; i++ {
		o, ok, err := c.Lookup(context.Background(), tcp)
		if err != nil || !ok || o.Package != "app" {
			t.Fatalf("tcp lookup %d = %+v %v %v", i, o, ok, err)
		}
	}
	if fo.calls[tcp] != 1 {
		t.Fatalf("tcp downstream calls = %d, want 1", fo.calls[tcp])
	}
	clk.Advance(9 * time.Second)
	if _, ok, _ := c.Lookup(context.Background(), tcp); !ok || fo.calls[tcp] != 1 {
		t.Fatalf("tcp expired early calls=%d", fo.calls[tcp])
	}
	clk.Advance(1 * time.Second)
	if _, ok, _ := c.Lookup(context.Background(), tcp); !ok || fo.calls[tcp] != 2 {
		t.Fatalf("tcp did not expire at 10s calls=%d", fo.calls[tcp])
	}

	if _, ok, _ := c.Lookup(context.Background(), udp); !ok {
		t.Fatal("udp first lookup failed")
	}
	clk.Advance(29 * time.Second)
	if _, ok, _ := c.Lookup(context.Background(), udp); !ok || fo.calls[udp] != 1 {
		t.Fatalf("udp expired early calls=%d", fo.calls[udp])
	}
	clk.Advance(1 * time.Second)
	if _, ok, _ := c.Lookup(context.Background(), udp); !ok || fo.calls[udp] != 2 {
		t.Fatalf("udp did not expire at 30s calls=%d", fo.calls[udp])
	}
	if st := c.Stats(); st.Lookups != 7 || st.Hits != 3 || st.Misses != 4 || st.OwnerMiss != 0 || st.Capacity != DefaultOwnerCacheCapacity {
		t.Fatalf("stats = %+v", st)
	}
}

func TestOwnerCacheLRUCapacityNegativeAndErrors(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	boomed := false
	fo := &fakeFlowOwner{fn: func(_ context.Context, flow FlowKey) (Owner, bool, error) {
		if flow.DPort == 99 && !boomed {
			boomed = true
			return Owner{}, false, errors.New("boom")
		}
		if flow.DPort == 98 {
			return Owner{}, false, nil
		}
		return Owner{Package: "app-" + string(rune('a'+flow.DPort))}, true, nil
	}}
	c := NewOwnerCacheWithOptions(fo, OwnerCacheOptions{Clock: clk, Capacity: 2})
	ctx := context.Background()
	f1, f2, f3 := flowKey(1), flowKey(2), flowKey(3)

	_, ok, _ := c.Lookup(ctx, f1)
	if !ok {
		t.Fatal("f1 not found")
	}
	_, ok, _ = c.Lookup(ctx, f2)
	if !ok {
		t.Fatal("f2 not found")
	}
	// Touch f1 so f2 becomes LRU.
	if _, ok, _ = c.Lookup(ctx, f1); !ok {
		t.Fatal("f1 cached miss")
	}
	if _, ok, _ = c.Lookup(ctx, f3); !ok {
		t.Fatal("f3 not found")
	}
	if c.Len() != 2 {
		t.Fatalf("len = %d, want 2", c.Len())
	}
	if st := c.Stats(); st.Evicts != 1 {
		t.Fatalf("evicts = %d, want 1", st.Evicts)
	}
	beforeF2 := fo.calls[f2]
	if _, ok, _ = c.Lookup(ctx, f2); !ok {
		t.Fatal("f2 refetch failed")
	}
	if fo.calls[f2] != beforeF2+1 {
		t.Fatalf("f2 was not evicted (calls %d -> %d)", beforeF2, fo.calls[f2])
	}
	// Inserting f2 evicted the LRU entry f1; refetching it calls downstream again.
	if _, ok, _ = c.Lookup(ctx, f1); !ok || fo.calls[f1] != 2 {
		t.Fatalf("f1 should have been evicted and refetched: calls=%d", fo.calls[f1])
	}

	// Error is not cached and is surfaced.
	if _, _, err := c.Lookup(ctx, flowKey(99)); err == nil {
		t.Fatal("expected downstream error")
	}
	if _, _, err := c.Lookup(ctx, flowKey(99)); err != nil {
		t.Fatalf("cached error: %v", err)
	}
	if fo.calls[flowKey(99)] != 2 {
		t.Fatalf("error cached, calls=%d", fo.calls[flowKey(99)])
	}
	// Negative result is cached.
	if _, ok, _ := c.Lookup(ctx, flowKey(98)); ok {
		t.Fatal("negative returned found")
	}
	if _, ok, _ := c.Lookup(ctx, flowKey(98)); ok || fo.calls[flowKey(98)] != 1 {
		t.Fatalf("negative cached calls=%d", fo.calls[flowKey(98)])
	}
	if st := c.Stats(); st.Misses < 3 || st.OwnerMiss < 2 || st.Errors != 1 {
		t.Fatalf("stats = %+v", st)
	}

	beforeInvalidate := fo.calls[f1]
	c.Invalidate(f1)
	if fo.calls[f1] != beforeInvalidate {
		t.Fatalf("invalidate affected calls: %d", fo.calls[f1])
	}
	if _, ok, _ := c.Lookup(ctx, f1); !ok || fo.calls[f1] != beforeInvalidate+1 {
		t.Fatalf("f1 not refetched after invalidate: %d", fo.calls[f1])
	}
	clk.Advance(11 * time.Second)
	if n := c.PurgeExpired(); n != 2 {
		t.Fatalf("purged = %d, want 2 (f1,f2 at capacity)", n)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.Lookup(ctx, f3); ok || err != nil {
		t.Fatalf("closed lookup = ok=%v err=%v", ok, err)
	}
}

func TestOwnerCacheNilDownstreamDegrades(t *testing.T) {
	var c *OwnerCache
	if _, ok, err := c.Lookup(context.Background(), FlowKey{}); ok || err != nil {
		t.Fatalf("nil cache = %v %v", ok, err)
	}
	c = NewOwnerCache(nil)
	if _, ok, err := c.Lookup(context.Background(), FlowKey{}); ok || err != nil {
		t.Fatalf("nil owner = %v %v", ok, err)
	}
	if st := c.Stats(); st.Misses != 1 || st.OwnerMiss != 1 {
		t.Fatalf("stats = %+v", st)
	}
}
