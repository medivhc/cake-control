package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/config"
	dpreg "github.com/medivhc/cake-control/internal/dataplane"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/telemetry"
	"github.com/medivhc/cake-control/internal/testutil"
)

func newTestServer(t *testing.T, deps Deps) (*Server, *store.SQLite) {
	t.Helper()
	st, err := store.Open(context.Background(), store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	deps.Store = st
	if deps.Telemetry == nil {
		deps.Telemetry = telemetry.New()
	}
	return New(config.Default(), deps), st
}

func do(t *testing.T, s *Server, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, bytes.NewReader(body))
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec
}

func TestHealthzAndVersion(t *testing.T) {
	s, _ := newTestServer(t, Deps{Version: "0.1.0", Commit: "abc"})
	rec := do(t, s, http.MethodGet, "/v1/healthz", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	rec = do(t, s, http.MethodGet, "/v1/version", nil)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != "0.1.0" || body["proto"] != float64(1) {
		t.Fatalf("body = %+v", body)
	}
}

func TestUnknownEndpointIs404Not501(t *testing.T) {
	s, _ := newTestServer(t, Deps{})
	rec := do(t, s, http.MethodGet, "/v1/nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if rec.Code == http.StatusNotImplemented {
		t.Fatal("must not return 501")
	}
}

func TestPolicyCRUDValidateAndActivate(t *testing.T) {
	s, st := newTestServer(t, Deps{})
	doc := testutil.Document()
	docBytes, err := apiv1.EncodeDocument(doc)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, s, http.MethodPost, "/v1/policies", docBytes)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/policies", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fixture"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/policies/fixture", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"wan0"`) {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/policies/fixture/revisions", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revision":1`) {
		t.Fatalf("revisions = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/policies/fixture/validate", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"valid":true`) {
		t.Fatalf("validate = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/policies/fixture/activate", []byte(`{"revision":1}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("activate = %d %s", rec.Code, rec.Body)
	}
	active, err := st.Active(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if active.Generation != 1 || active.Status != store.StatusPending {
		t.Fatalf("active = %+v", active)
	}
	rec = do(t, s, http.MethodGet, "/v1/state", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"policy_id":"fixture"`) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/links", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"wan0"`) {
		t.Fatalf("links = %d %s", rec.Code, rec.Body)
	}
}

func TestPolicyUpdateHonoursIfMatch(t *testing.T) {
	s, _ := newTestServer(t, Deps{})
	doc := testutil.Document()
	docBytes, _ := apiv1.EncodeDocument(doc)
	if rec := do(t, s, http.MethodPost, "/v1/policies", docBytes); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	doc.Name = "renamed"
	docBytes, _ = apiv1.EncodeDocument(doc)
	req := httptest.NewRequest(http.MethodPut, "/v1/policies/fixture", bytes.NewReader(docBytes))
	req.Header.Set("If-Match", `"99"`)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale If-Match = %d %s", rec.Code, rec.Body)
	}
	req = httptest.NewRequest(http.MethodPut, "/v1/policies/fixture", bytes.NewReader(docBytes))
	req.Header.Set("If-Match", `"1"`)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revision":2`) {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}
}

type fakeActivator struct {
	activated string
	rolled    string
}

func (f *fakeActivator) ActivatePolicy(_ context.Context, id string, rev int64) (apiv1.ApplyResult, error) {
	f.activated = id
	return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, ID: id, Revision: rev, Generation: 7, Status: "applied"}, nil
}

func (f *fakeActivator) RollbackPolicy(_ context.Context, id string) (apiv1.ApplyResult, error) {
	f.rolled = id
	return apiv1.ApplyResult{APIVersion: apiv1.APIVersion, ID: id, Generation: 8, Status: "applied"}, nil
}

func TestActivateAndRollbackUseActivator(t *testing.T) {
	act := &fakeActivator{}
	s, _ := newTestServer(t, Deps{Activator: act})
	rec := do(t, s, http.MethodPost, "/v1/policies/home/activate", []byte(`{"revision":2}`))
	if rec.Code != http.StatusAccepted || act.activated != "home" {
		t.Fatalf("activate = %d %s act=%+v", rec.Code, rec.Body, act)
	}
	rec = do(t, s, http.MethodPost, "/v1/policies/home/rollback", nil)
	if rec.Code != http.StatusAccepted || act.rolled != "home" {
		t.Fatalf("rollback = %d %s act=%+v", rec.Code, rec.Body, act)
	}
}

func TestDependentEndpointsReturn409Not501(t *testing.T) {
	s, _ := newTestServer(t, Deps{})
	for _, path := range []string{"/v1/autorate/wan0", "/v1/dataplanes/tuncake/restart"} {
		rec := do(t, s, http.MethodPost, path, nil)
		if rec.Code == http.StatusNotImplemented {
			t.Fatalf("%s returned 501", path)
		}
		if rec.Code != http.StatusConflict && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status = %d body=%s", path, rec.Code, rec.Body)
		}
	}
}

func TestRegistryReconnectAndObservabilityEndpoints(t *testing.T) {
	dp := testutil.NewFakeDataPlane("tuncake")
	reg := dpreg.NewRegistry()
	if err := reg.Register(dp); err != nil {
		t.Fatal(err)
	}
	s, st := newTestServer(t, Deps{Registry: reg})
	if err := st.AppendEvent(context.Background(), store.Event{Severity: "info", Code: "test", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodPost, "/v1/dataplanes/tuncake/reconnect", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tins":4`) {
		t.Fatalf("reconnect = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/events", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hello"`) {
		t.Fatalf("events = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/stats", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"available":false`) {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/audit", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit = %d %s", rec.Code, rec.Body)
	}
	backup := t.TempDir() + "/backup.db"
	rec = do(t, s, http.MethodPost, "/v1/db/backup", []byte(`{"path":"`+backup+`"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("backup = %d %s", rec.Code, rec.Body)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	s, _ := newTestServer(t, Deps{})
	body := bytes.Repeat([]byte("x"), apiv1.MaxDocumentBytes+1)
	rec := do(t, s, http.MethodPost, "/v1/policies", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversize = %d %s", rec.Code, rec.Body)
	}
}

func TestPeerAllowedDefaultsToDeny(t *testing.T) {
	if PeerAllowed(nil) {
		t.Fatal("W-11 must not authenticate by default")
	}
}
