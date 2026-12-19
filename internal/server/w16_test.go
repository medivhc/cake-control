package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/config"
	dpreg "github.com/medivhc/cake-control/internal/dataplane"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

type readyTestEnv struct {
	server *Server
	store  *store.SQLite
	reg    *dpreg.Registry
	cfg    config.Config
}

type readyTestOpts struct {
	doc    func() apiv1.Document
	planes []dataplane.DataPlane
	mutate func(*readyTestEnv)
}

func newReadyTestEnv(t *testing.T, opts readyTestOpts) *readyTestEnv {
	t.Helper()
	ctx := context.Background()
	cfg := config.Default()
	st, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	doc := testutil.Document()
	if opts.doc != nil {
		doc = opts.doc()
	}
	rev, err := st.SaveRevision(ctx, doc, "test")
	if err != nil {
		t.Fatal(err)
	}
	gen, err := st.Activate(ctx, doc.ID, rev.Revision, "test")
	if err != nil {
		t.Fatal(err)
	}
	planes := opts.planes
	if len(planes) == 0 {
		planes = []dataplane.DataPlane{testutil.NewFakeDataPlane("tuncake")}
	}
	reg := dpreg.NewRegistry()
	for _, dp := range planes {
		if err := reg.Register(dp); err != nil {
			t.Fatal(err)
		}
	}
	rec := reconcile.New(clock.New(), planes, st, nil)
	calls := make([]reconcile.Call, 0, len(planes))
	for _, dp := range planes {
		calls = append(calls, reconcile.Call{
			Plane: dp,
			Request: dataplane.ApplyRequest{
				Generation:     uint64(gen),
				IdempotencyKey: "ready-test-" + dp.Name(),
				Config: dataplane.Config{
					Link: "wan0", Direction: "ingress",
					Tuncake: &dataplane.TuncakeConfig{RateBits: 50_000_000},
				},
			},
		})
	}
	if err := rec.Apply(ctx, reconcile.Plan{Generation: uint64(gen), Hash: rev.Hash, Calls: calls}); err != nil {
		t.Fatal(err)
	}
	env := &readyTestEnv{
		server: New(cfg, Deps{Store: st, Reconcile: rec, Registry: reg, Telemetry: nil}),
		store:  st, reg: reg, cfg: cfg,
	}
	if opts.mutate != nil {
		opts.mutate(env)
	}
	return env
}

func (e *readyTestEnv) readyz(t *testing.T) (int, string) {
	t.Helper()
	rec := do(t, e.server, http.MethodGet, "/v1/readyz", nil)
	return rec.Code, rec.Body.String()
}

func TestReadyzJointHealthSuccess(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{})
	code, body := env.readyz(t)
	if code != http.StatusOK {
		t.Fatalf("readyz = %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "ready" {
		t.Fatalf("readyz body = %s", body)
	}
}

type readyErrStore struct {
	store.Store
	err error
}

func (s readyErrStore) CheckReady(context.Context) (store.Readiness, error) {
	return store.Readiness{}, s.err
}

type autorateReporterStub struct {
	failures map[string]int
}

func (a autorateReporterStub) SetAutorate(string, string) error { return nil }
func (a autorateReporterStub) AutorateConsecutiveFailures() map[string]int {
	return a.failures
}

type unavailableDP struct {
	*testutil.FakeDataPlane
	health dataplane.Health
	err    error
}

func (d *unavailableDP) Snapshot(context.Context) (dataplane.Snapshot, error) {
	if d.err != nil {
		return dataplane.Snapshot{}, d.err
	}
	return dataplane.Snapshot{Name: d.Name(), Health: d.health}, nil
}

func TestReadyzRejectsUnwritableDBAndReportsMigrateFailure(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{})
	env.server.deps.Store = readyErrStore{Store: env.store, err: errors.New("write probe: readonly")}
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "db not ready") || !strings.Contains(body, "readonly") {
		t.Fatalf("readyz = %d %s", code, body)
	}

	ctx := context.Background()
	unmigrated, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/unmigrated.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unmigrated.Close() })
	env2 := newReadyTestEnv(t, readyTestOpts{})
	env2.server.deps.Store = unmigrated
	code, body = env2.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "db not ready") {
		t.Fatalf("unmigrated readyz = %d %s", code, body)
	}
}

func TestReadyzRejectsPolicyThatNoLongerCompiles(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{
		doc: func() apiv1.Document {
			doc := testutil.Document()
			doc.Links[0].Rate.MinBps = 1 // min > initial, invalid on recompile
			return doc
		},
	})
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "active policy compile failed") {
		t.Fatalf("readyz = %d %s", code, body)
	}
}

func TestReadyzRejectsUnavailableOrMissingDataplaneUnlessOptional(t *testing.T) {
	unavailable := &unavailableDP{FakeDataPlane: testutil.NewFakeDataPlane("tuncake"), health: dataplane.HealthUnavailable}
	env := newReadyTestEnv(t, readyTestOpts{planes: []dataplane.DataPlane{unavailable}})
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "no dataplane online") {
		t.Fatalf("unavailable readyz = %d %s", code, body)
	}
	env.cfg.RequireDataPlane = false
	env.server.cfg = env.cfg
	code, body = env.readyz(t)
	if code != http.StatusOK {
		t.Fatalf("optional dataplane readyz = %d %s", code, body)
	}

	env.reg = dpreg.NewRegistry()
	env.server.deps.Registry = env.reg
	env.server.cfg.RequireDataPlane = true
	code, body = env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "no dataplane registered") {
		t.Fatalf("empty registry readyz = %d %s", code, body)
	}
	env.server.deps.Registry = nil
	code, body = env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "registry is not wired") {
		t.Fatalf("nil registry readyz = %d %s", code, body)
	}
}

func TestReadyzRejectsAutorateConsecutiveFailures(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{})
	env.server.deps.Autorate = autorateReporterStub{failures: map[string]int{"wan0": 2}}
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "autorate consecutive apply failures") ||
		!strings.Contains(body, "wan0=2") {
		t.Fatalf("readyz = %d %s", code, body)
	}
	env.server.deps.Autorate = autorateReporterStub{}
	code, body = env.readyz(t)
	if code != http.StatusOK {
		t.Fatalf("readyz without failures = %d %s", code, body)
	}
}

func TestReadyzReportsUnsupportedStoreProbe(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{})
	env.server.deps.Store = struct{ store.Store }{Store: env.store}
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "不支持就绪探测") {
		t.Fatalf("readyz = %d %s", code, body)
	}
}

func TestReadyzMissingReconcilerAndNonAppliedState(t *testing.T) {
	env := newReadyTestEnv(t, readyTestOpts{})
	env.server.deps.Reconcile = nil
	code, body := env.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "reconciler") {
		t.Fatalf("nil reconciler = %d %s", code, body)
	}
	env2 := newReadyTestEnv(t, readyTestOpts{})
	env2.server.deps.Reconcile = reconcile.New(clock.New(), nil, env2.store, nil)
	code, body = env2.readyz(t)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "state=pending") {
		t.Fatalf("pending readyz = %d %s", code, body)
	}
}
