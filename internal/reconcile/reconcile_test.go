package reconcile

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func tunReq(gen uint64, link string) dataplane.ApplyRequest {
	return dataplane.ApplyRequest{
		Generation: gen, ExpectedGeneration: gen - 1, IdempotencyKey: "policy:home:" + link,
		Config: dataplane.Config{Link: link, Tuncake: &dataplane.TuncakeConfig{RateBits: 1000}},
	}
}

func fwdReq(gen uint64, link string) dataplane.ApplyRequest {
	return dataplane.ApplyRequest{
		Generation: gen, ExpectedGeneration: gen - 1, IdempotencyKey: "policy:home:" + link,
		Config: dataplane.Config{Link: link, Fwdstack: &dataplane.FwdstackConfig{QueueKind: "cake"}},
	}
}

func newStore(t *testing.T) *store.SQLite {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveRevision(ctx, testutil.Document(), "test"); err != nil {
		t.Fatal(err)
	}
	return st
}

func activate(t *testing.T, st *store.SQLite, rev int64) {
	t.Helper()
	if _, err := st.Activate(context.Background(), "fixture", rev, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestApplyOnceMarksAppliedAndPersists(t *testing.T) {
	clk := testutil.NewVirtualClock()
	dp := testutil.NewFakeDataPlane("tuncake")
	st := newStore(t)
	activate(t, st, 1)
	r := New(clk, []dataplane.DataPlane{dp}, st, nil)

	err := r.ApplyOnce(context.Background(), 1, []dataplane.ApplyRequest{tunReq(1, "wan0")})
	if err != nil {
		t.Fatal(err)
	}
	status := r.Status()
	if status.AppliedGeneration != 1 || status.State != store.StatusApplied {
		t.Fatalf("status = %+v", status)
	}
	active, err := st.Active(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != store.StatusApplied || active.AppliedGeneration != 1 {
		t.Fatalf("active = %+v", active)
	}
}

func TestApplyRollsBackEarlierDataPlane(t *testing.T) {
	clk := testutil.NewVirtualClock()
	fwd := testutil.NewFakeDataPlane("fwdstack")
	tun := testutil.NewFakeDataPlane("tuncake")
	st := newStore(t)
	activate(t, st, 1)
	r := New(clk, []dataplane.DataPlane{fwd, tun}, st, nil)
	r.SetRetry(time.Millisecond, time.Millisecond, 1)

	if err := r.Apply(context.Background(), Plan{Generation: 1, Hash: "h1", Calls: []Call{
		{Plane: fwd, Request: fwdReq(1, "wan0")},
		{Plane: tun, Request: tunReq(1, "wan0")},
	}}); err != nil {
		t.Fatal(err)
	}

	activate(t, st, 1)
	tunFailure := errors.New("tuncake exploded")
	tun.SetApplyError(tunFailure)
	err := r.Apply(context.Background(), Plan{Generation: 2, Hash: "h2", Calls: []Call{
		{Plane: fwd, Request: fwdReq(2, "wan0")},
		{Plane: tun, Request: tunReq(2, "wan0")},
	}})
	if !errors.Is(err, tunFailure) {
		t.Fatalf("err = %v, want tuncake failure", err)
	}
	status := r.Status()
	if status.State != store.StatusDegraded {
		t.Fatalf("status = %+v", status)
	}
	applied := fwd.Applied()
	if len(applied) != 3 {
		t.Fatalf("fwd applied calls = %d, want 3 (two applies + rollback)", len(applied))
	}
	rollback := applied[2]
	if rollback.Generation != 1 || rollback.Config.Link != "wan0" {
		t.Fatalf("rollback request = %+v", rollback)
	}
	if !strings.HasPrefix(rollback.IdempotencyKey, "rollback:gen2:") {
		t.Fatalf("rollback key = %q, want failed generation prefix", rollback.IdempotencyKey)
	}
	active, _ := st.Active(context.Background())
	if active.Status != store.StatusDegraded {
		t.Fatalf("active = %+v", active)
	}
}

func TestApplyRollbackFailureMarksFailed(t *testing.T) {
	clk := testutil.NewVirtualClock()
	fwd := testutil.NewFakeDataPlane("fwdstack")
	tun := testutil.NewFakeDataPlane("tuncake")
	st := newStore(t)
	activate(t, st, 1)
	r := New(clk, []dataplane.DataPlane{fwd, tun}, st, nil)
	r.SetRetry(time.Millisecond, time.Millisecond, 1)
	tun.SetApplyError(errors.New("tuncake exploded"))

	err := r.Apply(context.Background(), Plan{Generation: 1, Hash: "h1", Calls: []Call{
		{Plane: fwd, Request: fwdReq(1, "wan0")},
		{Plane: tun, Request: tunReq(1, "wan0")},
	}})
	if err == nil {
		t.Fatal("expected failure")
	}
	if status := r.Status(); status.State != store.StatusFailed {
		t.Fatalf("status = %+v", status)
	}
	active, _ := st.Active(context.Background())
	if active.Status != store.StatusFailed {
		t.Fatalf("active = %+v", active)
	}
}

func TestApplyReconcilesTimeoutWithDescribe(t *testing.T) {
	clk := testutil.NewVirtualClock()
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithCapabilities(
		apiv1Caps(5),
	), testutil.WithApplyFunc(func(ctx context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
		return dataplane.ApplyResult{}, context.DeadlineExceeded
	}))
	r := New(clk, []dataplane.DataPlane{dp}, nil, nil)
	r.SetRetry(time.Millisecond, time.Millisecond, 1)

	req := tunReq(5, "wan0")
	if err := r.Apply(context.Background(), Plan{Generation: 5, Calls: []Call{{Plane: dp, Request: req}}}); err != nil {
		t.Fatalf("describe reconcile: %v", err)
	}
	if st := r.Status(); st.State != store.StatusApplied || st.AppliedGeneration != 5 {
		t.Fatalf("status = %+v", st)
	}
}

func TestApplyDoesNotRetryRejectedOrConflict(t *testing.T) {
	for _, want := range []error{dataplane.ErrConflict, dataplane.ErrRejected} {
		t.Run(want.Error(), func(t *testing.T) {
			var calls int32
			dp := testutil.NewFakeDataPlane("tuncake", testutil.WithApplyFunc(
				func(ctx context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
					atomic.AddInt32(&calls, 1)
					return dataplane.ApplyResult{}, want
				}))
			r := New(testutil.NewVirtualClock(), []dataplane.DataPlane{dp}, nil, nil)
			r.SetRetry(time.Millisecond, time.Millisecond, 3)
			err := r.Apply(context.Background(), Plan{Generation: 1, Calls: []Call{{Plane: dp, Request: tunReq(1, "wan0")}}})
			if !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Fatalf("calls = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestApplyRequiresRestartPersistsPendingRestart(t *testing.T) {
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithApplyFunc(
		func(ctx context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
			return dataplane.ApplyResult{}, dataplane.ErrRequiresRestart
		}))
	st := newStore(t)
	activate(t, st, 1)
	r := New(testutil.NewVirtualClock(), []dataplane.DataPlane{dp}, st, nil)
	if err := r.Apply(context.Background(), Plan{Generation: 1, Hash: "h", Calls: []Call{{Plane: dp, Request: tunReq(1, "wan0")}}}); err != nil {
		t.Fatal(err)
	}
	if st := r.Status(); st.State != store.StatusPendingRestart || !st.RequiresRestart {
		t.Fatalf("status = %+v", st)
	}
	active, _ := st.Active(context.Background())
	if active.Status != store.StatusPendingRestart {
		t.Fatalf("active = %+v", active)
	}
}

func TestRetryDelayCapsAtMax(t *testing.T) {
	if got := RetryDelay(time.Second, 30*time.Second, 0); got != time.Second {
		t.Fatalf("attempt 0 = %v", got)
	}
	if got := RetryDelay(time.Second, 30*time.Second, 4); got != 16*time.Second {
		t.Fatalf("attempt 4 = %v", got)
	}
	if got := RetryDelay(time.Second, 30*time.Second, 9); got != 30*time.Second {
		t.Fatalf("attempt 9 = %v", got)
	}
}

func apiv1Caps(gen uint64) (c apiv1.Capabilities) {
	c.Name = "tuncake"
	c.Proto = 1
	c.Generation = gen
	c.Tins = 4
	c.TinOrder = []uint8{1, 0, 2, 3}
	return c
}
