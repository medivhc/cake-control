package dataplane

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/testutil"
)

type flakyCapDP struct {
	*testutil.FakeDataPlane
	mu        sync.Mutex
	calls     int
	failCalls int
}

func (d *flakyCapDP) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	d.mu.Lock()
	d.calls++
	fail := d.calls <= d.failCalls
	d.mu.Unlock()
	if fail {
		return apiv1.Capabilities{}, errors.New("dataplane offline")
	}
	return d.FakeDataPlane.Capabilities(ctx)
}

func TestSupervisorBackoffReconnectAndEvents(t *testing.T) {
	dp := &flakyCapDP{FakeDataPlane: testutil.NewFakeDataPlane("tuncake"), failCalls: 2}
	clk := clock.NewVirtual(time.Unix(100, 0).UTC())
	bus := event.NewBus()
	defer bus.Close()
	ch := bus.Subscribe(16)
	sup := NewSupervisor(clk, dp)
	sup.SetEventBus(bus)

	if err := sup.Start(context.Background()); err == nil {
		t.Fatal("Start must report initial hello failure")
	}
	if sup.State().Up {
		t.Fatal("supervisor marked up despite failed hello")
	}
	// Advance the virtual clock one-second steps without sleeping; the retry
	// loop registers a 1s timer then a 2s timer (1s→2s exponential backoff).
	for i := 0; i < 10000 && !sup.State().Up; i++ {
		clk.Advance(time.Second)
		runtime.Gosched()
	}
	if st := sup.State(); !st.Up || st.Generation != 0 || st.LastError != "" {
		t.Fatalf("state after reconnect = %+v", st)
	}
	dp.mu.Lock()
	calls := dp.calls
	dp.mu.Unlock()
	if calls != 3 {
		t.Fatalf("Capabilities calls = %d, want 3 (1 initial + 1s retry + 2s retry)", calls)
	}
	var kinds []string
	for {
		select {
		case e := <-ch:
			kinds = append(kinds, e.Kind)
			if e.Kind == "dataplane.connected" {
				goto drained
			}
		default:
			runtime.Gosched()
			continue
		}
	}
drained:
	if len(kinds) != 3 || kinds[0] != "dataplane.reconnect_failed" ||
		kinds[1] != "dataplane.reconnect_failed" || kinds[2] != "dataplane.connected" {
		t.Fatalf("event kinds = %v", kinds)
	}
	if err := sup.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sup.State().Up {
		t.Fatal("Stop must mark supervisor offline")
	}
}

func TestSupervisorStopCancelsPendingRetry(t *testing.T) {
	dp := &flakyCapDP{FakeDataPlane: testutil.NewFakeDataPlane("tuncake"), failCalls: 1000}
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	sup := NewSupervisor(clk, dp)
	_ = sup.Start(context.Background())
	if err := sup.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := dp.calls
	for i := 0; i < 10; i++ {
		clk.Advance(30 * time.Second)
		runtime.Gosched()
	}
	if dp.calls != before {
		t.Fatalf("retry loop kept running after Stop: calls %d -> %d", before, dp.calls)
	}
}

func TestRegistryReconnectPublishesEvents(t *testing.T) {
	dp := &flakyCapDP{FakeDataPlane: testutil.NewFakeDataPlane("tuncake"), failCalls: 1}
	bus := event.NewBus()
	defer bus.Close()
	ch := bus.Subscribe(4)
	reg := NewRegistry()
	reg.SetEventBus(bus)
	if err := reg.Register(dp); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Reconnect(context.Background(), "tuncake"); err == nil {
		t.Fatal("Reconnect must surface capability error")
	}
	caps, err := reg.Reconnect(context.Background(), "tuncake")
	if err != nil || caps.Name != "tuncake" {
		t.Fatalf("Reconnect caps=%+v err=%v", caps, err)
	}
	if _, err := reg.Reconnect(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown reconnect err = %v", err)
	}
	first := <-ch
	second := <-ch
	if first.Kind != "dataplane.reconnect_failed" || second.Kind != "dataplane.reconnected" {
		t.Fatalf("events = %q, %q", first.Kind, second.Kind)
	}
}
