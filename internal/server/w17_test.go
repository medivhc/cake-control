package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/store"
)

func TestBackupMetadataAndVerifyEndpoint(t *testing.T) {
	s, _ := newTestServer(t, Deps{})
	backup := filepath.Join(t.TempDir(), "backup.db")
	rec := do(t, s, http.MethodPost, "/v1/db/backup", []byte(`{"path":"`+backup+`"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("backup = %d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["path"] != backup || body["schema_version"] != float64(1) ||
		body["migrations"] != float64(1) || len(body["sha256"].(string)) != 64 ||
		body["size_bytes"].(float64) <= 0 {
		t.Fatalf("backup response = %+v", body)
	}

	rec = do(t, s, http.MethodPost, "/v1/db/verify", []byte(`{"path":"`+backup+`"}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) ||
		!strings.Contains(rec.Body.String(), `"schema_version":1`) {
		t.Fatalf("verify = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/db/verify", []byte(`{}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "backup.path_required") {
		t.Fatalf("verify missing path = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/db/verify", []byte(`{"path":"/nonexistent/backup.db"}`))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "backup.invalid") {
		t.Fatalf("verify missing file = %d %s", rec.Code, rec.Body)
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corrupt, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = do(t, s, http.MethodPost, "/v1/db/verify", []byte(`{"path":"`+corrupt+`"}`))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("verify corrupt = %d %s", rec.Code, rec.Body)
	}
	badJSON := do(t, s, http.MethodPost, "/v1/db/verify", []byte(`{`))
	if badJSON.Code != http.StatusBadRequest {
		t.Fatalf("verify bad json = %d %s", badJSON.Code, badJSON.Body)
	}
}

func TestDegradedReadonlyStoreRejectsWrites(t *testing.T) {
	lg := store.LastGood{
		Generation: 3, Hash: "h3", PolicyID: "fixture", Revision: 2,
		CompiledAt: time.Unix(100, 0).UTC(),
		Configs:    map[string]dataplane.Config{},
	}
	ro := store.NewLastGoodStore(lg, "db corrupt")
	s := New(config.Default(), Deps{Store: ro})
	rec := do(t, s, http.MethodGet, "/v1/state", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"policy_id":"fixture"`) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/v1/events", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"events":[]`) {
		t.Fatalf("events = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/db/backup", []byte(`{"path":"/tmp/x.db"}`))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.degraded_readonly") {
		t.Fatalf("backup in readonly = %d %s", rec.Code, rec.Body)
	}
	doc := `{"apiVersion":"cake-control/v1","id":"x","name":"x","links":[{"link":"wan0","direction":"egress","rate":{"min_bps":1000000,"max_bps":10000000}}]}`
	rec = do(t, s, http.MethodPost, "/v1/policies", []byte(doc))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.degraded_readonly") {
		t.Fatalf("create in readonly = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodPost, "/v1/autorate/wan0", []byte(`{"mode":"off"}`))
	if rec.Code == http.StatusNotImplemented {
		t.Fatalf("autorate readonly returned 501: %s", rec.Body)
	}
}
