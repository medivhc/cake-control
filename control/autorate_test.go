package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/testutil"
)

func newAutorateController(t *testing.T, dp dataplane.DataPlane, clk clock.Clock) *Controller {
	t.Helper()
	c, err := New(Options{
		DBPath:    t.TempDir() + "/state.db",
		DataPlane: dp,
		Clock:     clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func autorateSnapshot(clk *clock.VirtualClock) dataplane.Snapshot {
	return dataplane.Snapshot{
		Name:   "tuncake",
		At:     clk.Now(),
		Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"wan0": {
				Name: "wan0", Up: true, RateBps: 20_000_000, Packets: 1000,
				BacklogBytes: 1,
				BaseDelayNS:  int64(20 * time.Millisecond),
				PeakDelayNS:  int64(200 * time.Microsecond),
				AvgDelayNS:   int64(200 * time.Microsecond),
			},
		},
		Capacity: &dataplane.CapacitySample{Seq: 1, At: clk.Now(), EstimatedPeakBps: 100_000_000},
	}
}

func saveAndActivate(t *testing.T, c *Controller, mutate func(*apiv1.Document)) {
	t.Helper()
	ctx := context.Background()
	doc := testutil.Document()
	if mutate != nil {
		mutate(&doc)
	}
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivatePolicy(ctx, doc.ID, 1); err != nil {
		t.Fatal(err)
	}
}

func TestSetAutorateUpdatesPolicyPersistenceAndEvents(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	c := newAutorateController(t, testutil.NewFakeDataPlane("tuncake"), clk)
	saveAndActivate(t, c, nil)

	if err := c.SetAutorate("wan0", "codel"); err != nil {
		t.Fatalf("SetAutorate codel: %v", err)
	}
	pol, ok := c.ar.Policy("wan0")
	if !ok || pol.Mode != autorate.ModeCoDel {
		t.Fatalf("controller policy = %+v ok=%v", pol, ok)
	}
	list, err := c.store.ListAutorate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Mode != "codel" || list[0].State != string(autorate.StateInit) || list[0].RateBps == 0 {
		t.Fatalf("persisted autorate state = %+v", list)
	}
	events, err := c.store.ListEvents(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range events {
		if ev.Code == "autorate.mode" && ev.LinkID == "wan0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("autorate.mode event missing: %+v", events)
	}

	if err := c.SetAutorate("wan0", "off"); err != nil {
		t.Fatalf("SetAutorate off: %v", err)
	}
	list, _ = c.store.ListAutorate(ctx)
	if len(list) != 1 || list[0].Mode != "off" || list[0].State != "off" {
		t.Fatalf("off state = %+v", list)
	}
	if err := c.SetAutorate("wan0", "bogus"); !errors.Is(err, ErrInvalidAutorateMode) {
		t.Fatalf("bogus mode err = %v, want ErrInvalidAutorateMode", err)
	}
	if err := c.SetAutorate("wan9", "hybrid"); !errors.Is(err, autorate.ErrUnknownLink) {
		t.Fatalf("unknown link err = %v, want ErrUnknownLink", err)
	}
}

func TestAutorateTickChangesRate(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithSnapshot(autorateSnapshot(clk)))
	c := newAutorateController(t, dp, clk)
	saveAndActivate(t, c, func(doc *apiv1.Document) {
		doc.Links[0].Rate.InitialBps = 40_000_000
	})
	if len(dp.Applied()) != 1 {
		t.Fatalf("initial policy apply count = %d", len(dp.Applied()))
	}
	clk.Advance(250 * time.Millisecond)
	processed, err := c.TickAutorate(ctx)
	if err != nil {
		t.Fatalf("TickAutorate: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d", processed)
	}
	applied := dp.Applied()
	if len(applied) != 2 {
		t.Fatalf("applied count = %d, want 2 (init tick rate 40M)", len(applied))
	}
	req := applied[1]
	if !strings.HasPrefix(req.IdempotencyKey, "autorate:wan0:") || req.Config.Tuncake == nil {
		t.Fatalf("autorate apply request = %+v", req)
	}
	if req.Config.Tuncake.RateBits != 40_000_000 || req.Config.Tuncake.AutorateIngress == nil || !*req.Config.Tuncake.AutorateIngress {
		t.Fatalf("autorate tuncake config = %+v", req.Config.Tuncake)
	}
	if req.Config.Link != "wan0" || req.Config.Direction != "ingress" {
		t.Fatalf("autorate apply config = %+v", req.Config)
	}
	list, err := c.store.ListAutorate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].RateBps != 40_000_000 || list[0].State != string(autorate.StateProbe) || list[0].PeakBps != 100_000_000 {
		t.Fatalf("persisted state = %+v", list)
	}
	events, err := c.store.ListEvents(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	foundState := false
	for _, ev := range events {
		if ev.Code == "autorate.state" && ev.LinkID == "wan0" {
			foundState = true
		}
	}
	if !foundState {
		t.Fatalf("autorate.state event missing: %+v", events)
	}
}

func TestAutorateApplyFailuresDisableAfterFive(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	failAutorate := false
	attempts := 0
	dp := testutil.NewFakeDataPlane("tuncake",
		testutil.WithSnapshot(autorateSnapshot(clk)),
		testutil.WithApplyFunc(func(_ context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
			if failAutorate && strings.HasPrefix(req.IdempotencyKey, "autorate:") {
				attempts++
				return dataplane.ApplyResult{}, fmt.Errorf("%w: injected failure", dataplane.ErrRejected)
			}
			return dataplane.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
		}),
	)
	c := newAutorateController(t, dp, clk)
	saveAndActivate(t, c, func(doc *apiv1.Document) {
		doc.Links[0].Rate.InitialBps = 40_000_000
	})
	failAutorate = true

	for i := 0; i < 40 && attempts < autorate.MaxApplyFailures; i++ {
		beforeAttempts := attempts
		clk.Advance(250 * time.Millisecond)
		_, err := c.TickAutorate(ctx)
		if attempts > beforeAttempts {
			if err == nil {
				t.Fatal("apply failure was not returned")
			}
		} else if err != nil {
			t.Fatalf("unexpected tick error without apply attempt: %v", err)
		}
	}
	if attempts != autorate.MaxApplyFailures {
		t.Fatalf("autorate apply attempts = %d, want %d", attempts, autorate.MaxApplyFailures)
	}
	st, ok := c.ar.State("wan0")
	if !ok || !st.Disabled || st.State != autorate.StateFallback || st.ApplyFailures != autorate.MaxApplyFailures {
		t.Fatalf("controller state after failures = %+v ok=%v", st, ok)
	}
	list, err := c.store.ListAutorate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].State != string(autorate.StateFallback) || list[0].RateBps == 0 {
		t.Fatalf("persisted state after failures = %+v", list)
	}
	events, err := c.store.ListEvents(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	failed, disabled := 0, 0
	for _, ev := range events {
		switch ev.Code {
		case "autorate.apply_failed":
			failed++
		case "autorate.disabled":
			disabled++
		}
	}
	if failed != autorate.MaxApplyFailures || disabled != 1 {
		t.Fatalf("failure events: failed=%d disabled=%d", failed, disabled)
	}

	clk.Advance(250 * time.Millisecond)
	if processed, err := c.TickAutorate(ctx); err != nil || processed != 1 {
		t.Fatalf("disabled tick processed=%d err=%v", processed, err)
	}
	if attempts != autorate.MaxApplyFailures {
		t.Fatalf("disabled controller still attempted apply: %d", attempts)
	}
	st2, _ := c.ar.State("wan0")
	if st2.RateBps != st.RateBps || !st2.Disabled {
		t.Fatalf("disabled state changed rate: before=%+v after=%+v", st, st2)
	}
}

func TestAutorateUnsupportedCapabilityReturnsExplicitError(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	caps := apiv1.Capabilities{
		Name: "tuncake", Version: "test", Proto: 1, Tins: 4,
		Features: []string{"hot-rate", "flow-stats"},
	}
	dp := testutil.NewFakeDataPlane("tuncake",
		testutil.WithSnapshot(autorateSnapshot(clk)),
		testutil.WithCapabilities(caps),
	)
	c := newAutorateController(t, dp, clk)
	saveAndActivate(t, c, nil)
	before := len(dp.Applied())
	clk.Advance(250 * time.Millisecond)
	processed, err := c.TickAutorate(ctx)
	if err == nil || !errors.Is(err, dataplane.ErrUnsupported) {
		t.Fatalf("TickAutorate err = %v, want ErrUnsupported", err)
	}
	if processed != 0 || len(dp.Applied()) != before {
		t.Fatalf("unsupported tick processed=%d applied=%d before=%d", processed, len(dp.Applied()), before)
	}
	events, _ := c.store.ListEvents(ctx, 50)
	found := false
	for _, ev := range events {
		if ev.Code == "autorate.unsupported" && ev.LinkID == "wan0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("autorate.unsupported event missing: %+v", events)
	}
}
