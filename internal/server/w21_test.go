package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/store"
)

func TestMigrateEndpointAppliesPendingAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(config.Default(), Deps{Store: st})

	rec := do(t, s, http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("first migrate = %d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["schema_version"] != float64(1) ||
		body["expected_schema_version"] != float64(1) ||
		body["migrations"] != float64(1) || body["applied_migrations"] != float64(1) {
		t.Fatalf("first migrate body = %+v", body)
	}
	if ready, err := st.CheckReady(ctx); err != nil || !ready.Migrated || !ready.Writable {
		t.Fatalf("ready after migrate = %+v err=%v", ready, err)
	}

	rec = do(t, s, http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second migrate = %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["schema_version"] != float64(1) ||
		body["applied_migrations"] != float64(0) || body["migrations"] != float64(1) {
		t.Fatalf("second migrate body = %+v", body)
	}
}

type migrateFailStore struct {
	store.Store
	err error
}

func (m migrateFailStore) Migrate(context.Context) error { return m.err }

type migrateReporterFailStore struct {
	store.Store
	err error
}

func (m migrateReporterFailStore) MigrateWithReport(context.Context) (store.MigrationReport, error) {
	return store.MigrationReport{}, m.err
}

type migrateCheckFailStore struct {
	*store.SQLite
	err error
}

func (m migrateCheckFailStore) CheckReady(context.Context) (store.Readiness, error) {
	return store.Readiness{}, m.err
}

type migrateFallbackReadyStore struct {
	store.Store
	checker store.ReadyChecker
}

func (m migrateFallbackReadyStore) CheckReady(ctx context.Context) (store.Readiness, error) {
	return m.checker.CheckReady(ctx)
}

func TestMigrateEndpointFallbackStoreUsesReadyChecker(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wrapped := migrateFallbackReadyStore{Store: struct{ store.Store }{Store: st}, checker: st}
	s := New(config.Default(), Deps{Store: wrapped})
	rec := do(t, s, http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback migrate = %d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["schema_version"] != float64(1) ||
		body["expected_schema_version"] != float64(1) || body["applied_migrations"] != float64(0) {
		t.Fatalf("fallback migrate body = %+v", body)
	}
}

func TestMigrateEndpointErrors(t *testing.T) {
	rec := do(t, New(config.Default(), Deps{}), http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.unavailable") {
		t.Fatalf("nil store = %d %s", rec.Code, rec.Body)
	}

	lg := store.LastGood{
		Generation: 3, Hash: "h3", PolicyID: "fixture", Revision: 2,
		CompiledAt: time.Unix(100, 0).UTC(),
		Configs:    map[string]dataplane.Config{},
	}
	ro := store.NewLastGoodStore(lg, "db corrupt")
	rec = do(t, New(config.Default(), Deps{Store: ro}), http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.degraded_readonly") {
		t.Fatalf("readonly store = %d %s", rec.Code, rec.Body)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, store.OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	failing := migrateReporterFailStore{Store: st, err: errors.New("disk full")}
	rec = do(t, New(config.Default(), Deps{Store: failing}), http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "db.migrate_failed") ||
		!strings.Contains(rec.Body.String(), "disk full") {
		t.Fatalf("reporter failure = %d %s", rec.Code, rec.Body)
	}

	fallbackFail := migrateFailStore{Store: st, err: errors.New("legacy store failed")}
	rec = do(t, New(config.Default(), Deps{Store: fallbackFail}), http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "legacy store failed") {
		t.Fatalf("fallback failure = %d %s", rec.Code, rec.Body)
	}

	if _, err := st.MigrateWithReport(ctx); err != nil {
		t.Fatal(err)
	}
	checkFail := migrateCheckFailStore{SQLite: st, err: errors.New("ready check boom")}
	rec = do(t, New(config.Default(), Deps{Store: checkFail}), http.MethodPost, "/v1/db/migrate", nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "ready check boom") {
		t.Fatalf("post-migrate check failure = %d %s", rec.Code, rec.Body)
	}
}
