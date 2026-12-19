package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/telemetry"
)

func TestMetricsEndpointAndAPIRequestCounts(t *testing.T) {
	s, _ := newTestServer(t, Deps{Version: "1.2.3", Commit: "cafebabe"})
	if rec := do(t, s, http.MethodGet, "/v1/healthz", nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	if rec := do(t, s, http.MethodGet, "/v1/does-not-exist", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing route = %d", rec.Code)
	}
	if rec := do(t, s, http.MethodGet, "/v1/stats?window=bad", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad window = %d", rec.Code)
	}
	rec := do(t, s, http.MethodGet, "/metrics", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("content-type = %q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`cake_control_build_info{version="1.2.3",commit="cafebabe"} 1`,
		`cake_control_up 1`,
		`cake_control_api_requests_total{method="GET",code="200"} 1`,
		`cake_control_api_requests_total{method="GET",code="404"} 1`,
		`cake_control_api_requests_total{method="GET",code="400"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	// /v1/metrics 是同一文本端点的别名；第一次 scrape 自身在响应后计入 200。
	rec = do(t, s, http.MethodGet, "/v1/metrics", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/metrics = %d", rec.Code)
	}
	rec = do(t, s, http.MethodGet, "/metrics", nil)
	if !strings.Contains(rec.Body.String(), `cake_control_api_requests_total{method="GET",code="200"} 3`) {
		t.Fatalf("scrape requests not counted:\n%s", rec.Body.String())
	}
}

func TestStatsWindowAndAggregation(t *testing.T) {
	base := time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)
	tm := telemetry.NewWithOptions(telemetry.Options{RollupCapacity: 16, Bucket: time.Minute})
	tm.Observe(dataplane.Snapshot{
		Name: "tuncake", At: base, Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{"wan0": {RateBps: 100, Bytes: 10}},
	})
	tm.Observe(dataplane.Snapshot{
		Name: "tuncake", At: base.Add(time.Minute), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{"wan0": {RateBps: 200, Bytes: 30}},
	})
	tm.Observe(dataplane.Snapshot{
		Name: "tuncake", At: base.Add(2 * time.Minute), Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{"wan0": {RateBps: 300, Bytes: 60}},
	})
	tm.ObserveEvent("apply_failed", "warn", base)
	s, _ := newTestServer(t, Deps{Telemetry: tm})

	rec := do(t, s, http.MethodGet, "/v1/stats", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	var full map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if full["available"] != true || full["history"] != float64(3) {
		t.Fatalf("stats = %+v", full)
	}
	if _, ok := full["window"]; ok {
		t.Fatalf("window should be omitted without query: %+v", full)
	}
	if rollups, ok := full["rollups"].([]any); !ok || len(rollups) != 3 {
		t.Fatalf("rollups = %#v", full["rollups"])
	}
	if counts, ok := full["event_count"].([]any); !ok || len(counts) != 1 {
		t.Fatalf("event_count = %#v", full["event_count"])
	}
	snap, _ := full["snapshot"].(map[string]any)
	if snap == nil || snap["name"] != "tuncake" {
		t.Fatalf("snapshot = %#v", full["snapshot"])
	}

	rec = do(t, s, http.MethodGet, "/v1/stats?window=30s", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("windowed stats = %d %s", rec.Code, rec.Body)
	}
	var win map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &win); err != nil {
		t.Fatal(err)
	}
	if win["window"] != "30s" {
		t.Fatalf("window echo = %#v", win["window"])
	}
	winRollups, _ := win["rollups"].([]any)
	if len(winRollups) != 1 {
		t.Fatalf("30s rollups = %#v", win["rollups"])
	}
	// 1m 锚定最新快照时包含边界桶 4:01 与 4:02。
	rec = do(t, s, http.MethodGet, "/v1/stats?window=1m", nil)
	win = map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &win); err != nil {
		t.Fatal(err)
	}
	if rs, _ := win["rollups"].([]any); len(rs) != 2 {
		t.Fatalf("1m rollups = %#v", win["rollups"])
	}
	if got := win["history"]; got != float64(3) {
		t.Fatalf("history = %v", got)
	}

	for _, q := range []string{"abc", "0", "-5m", "0s"} {
		rec = do(t, s, http.MethodGet, "/v1/stats?window="+q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("window=%s status = %d body=%s", q, rec.Code, rec.Body)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Fatalf("window=%s content-type = %q", q, ct)
		}
		var p struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code != "stats.invalid_window" {
			t.Fatalf("window=%s problem = %+v err=%v", q, p, err)
		}
	}
}

func TestStatsAndMetricsWithoutTelemetry(t *testing.T) {
	s := New(config.Default(), Deps{})
	rec := do(t, s, http.MethodGet, "/v1/stats", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"server.unavailable"`) {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, s, http.MethodGet, "/metrics", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cake_control_up 1") {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body)
	}
}

func TestMetricsEndpointReportsDBFileSize(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	if err := os.WriteFile(dbPath, []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DBPath = dbPath
	s := New(cfg, Deps{Telemetry: telemetry.New(), Version: "v", Commit: "c"})
	rec := do(t, s, http.MethodGet, "/metrics", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cake_control_db_size_bytes 16") {
		t.Fatalf("metrics db size = %d %s", rec.Code, rec.Body)
	}
}

func TestStatusRecorderKeepsFirstStatusAndUnwraps(t *testing.T) {
	rw := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: rw, status: http.StatusOK}
	sr.WriteHeader(http.StatusCreated)
	sr.WriteHeader(http.StatusInternalServerError)
	if sr.status != http.StatusCreated || rw.Code != http.StatusCreated {
		t.Fatalf("status = %d recorder = %d", sr.status, rw.Code)
	}
	if sr.Unwrap() != rw {
		t.Fatal("Unwrap must return underlying ResponseWriter")
	}
}
