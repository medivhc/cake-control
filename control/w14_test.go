package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func TestHandlerWiresControllerEndpoints(t *testing.T) {
	ctx := context.Background()
	dp := testutil.NewFakeDataPlane("tuncake")
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: dp})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	h := c.Handler("1.2.3", "deadbeef")
	doc := testutil.Document()
	docBytes, err := apiv1.EncodeDocument(doc)
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodPost, "/v1/policies", docBytes)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body)
	}
	rec = do(http.MethodPost, "/v1/policies/fixture/activate", []byte(`{"revision":1}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("activate status = %d body=%s", rec.Code, rec.Body)
	}
	rec = do(http.MethodGet, "/v1/state", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"policy_id":"fixture"`) ||
		!strings.Contains(rec.Body.String(), `"status":"applied"`) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
	rec = do(http.MethodGet, "/v1/version", nil)
	var version map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &version); err != nil {
		t.Fatal(err)
	}
	if version["version"] != "1.2.3" || version["commit"] != "deadbeef" {
		t.Fatalf("version body = %+v", version)
	}
}

type flakyCapDP struct {
	*testutil.FakeDataPlane
	fail bool
}

func (d *flakyCapDP) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	if d.fail {
		return apiv1.Capabilities{}, errors.New("dataplane offline")
	}
	return d.FakeDataPlane.Capabilities(ctx)
}

func TestStartReconcilesPendingAndPollsTelemetry(t *testing.T) {
	ctx := context.Background()
	db := t.TempDir() + "/state.db"
	st, err := store.Open(ctx, store.OpenOptions{Path: db})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveRevision(ctx, testutil.Document(), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Activate(ctx, "fixture", 1, "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	snap := dataplane.Snapshot{
		Name: "tuncake", At: time.Unix(1, 0).UTC(), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{"wan0": {Name: "wan0", Up: true, RateBps: 123}},
	}
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithSnapshot(snap))
	clk := clock.NewVirtual(time.Unix(100, 0).UTC())
	c, err := New(Options{DBPath: db, DataPlane: dp, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := c.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	// Start performs startup reconcile synchronously for pending generations.
	active, err := c.store.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != store.StatusApplied || active.AppliedGeneration != active.Generation {
		t.Fatalf("active after startup reconcile = %+v", active)
	}
	if len(dp.Applied()) != 1 {
		t.Fatalf("applied = %d, want 1", len(dp.Applied()))
	}
	// Telemetry snapshot is polled before the maintenance loop starts.
	req := httptest.NewRequest(http.MethodGet, "/v1/stats", nil)
	rec := httptest.NewRecorder()
	c.Handler("v", "c").ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"available":true`) ||
		!strings.Contains(rec.Body.String(), `"rate_bps":123`) {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStartDegradesWhenDataplaneOfflineThenRetries(t *testing.T) {
	ctx := context.Background()
	db := t.TempDir() + "/state.db"
	st, err := store.Open(ctx, store.OpenOptions{Path: db})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveRevision(ctx, testutil.Document(), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Activate(ctx, "fixture", 1, "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dp := &flakyCapDP{FakeDataPlane: testutil.NewFakeDataPlane("tuncake"), fail: true}
	clk := clock.NewVirtual(time.Unix(200, 0).UTC())
	c, err := New(Options{DBPath: db, DataPlane: dp, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := c.Start(runCtx); err != nil {
		t.Fatalf("Start must not crash when dataplane is offline: %v", err)
	}
	active, err := c.store.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != store.StatusDegraded || !strings.Contains(active.LastError, "offline") {
		t.Fatalf("active after offline start = %+v", active)
	}
	// Once the dataplane returns, force a reconcile (the loop uses the same path).
	dp.fail = false
	if err := c.tryReconcile(ctx, true); err != nil {
		t.Fatalf("retry reconcile: %v", err)
	}
	active, err = c.store.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != store.StatusApplied || active.AppliedGeneration != active.Generation {
		t.Fatalf("active after retry = %+v", active)
	}
	cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
