package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func TestRetentionPruneAndWeeklyVacuum(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := clock.NewVirtual(now)
	dbPath := t.TempDir() + "/state.db"
	c, err := New(Options{
		DBPath:    dbPath,
		Clock:     clk,
		Retention: &RetentionPolicy{AuditDays: 10, EventsDays: 1, SamplesDays: 1, TelemetryDays: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if c.retention.AuditDays != 10 || c.retention.EventsDays != 1 {
		t.Fatalf("retention = %+v", c.retention)
	}

	// 直接写入跨保留期的行，验证配置天数生效且策略历史不受影响。
	if err := c.store.AppendEvent(ctx, store.Event{At: now.AddDate(0, 0, -2), Severity: "info", Code: "old.event", Message: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := c.store.AppendEvent(ctx, store.Event{At: now.Add(-time.Hour), Severity: "info", Code: "new.event", Message: "new"}); err != nil {
		t.Fatal(err)
	}
	if err := c.store.AppendSample(ctx, store.Sample{LinkID: "wan0", At: now.AddDate(0, 0, -2), State: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := c.store.AppendAudit(ctx, store.AuditEntry{At: now.AddDate(0, 0, -11), Actor: "old", Action: "test", ObjectType: "x", ObjectID: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.store.AppendAudit(ctx, store.AuditEntry{At: now.AddDate(0, 0, -9), Actor: "new", Action: "test", ObjectType: "x", ObjectID: "1"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.pruneOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != 1 || res.AutorateSamples != 1 || res.AuditEntries != 1 {
		t.Fatalf("prune result = %+v", res)
	}
	events, err := c.store.ListEvents(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var kept []store.Event
	for _, e := range events {
		if e.Code == "new.event" {
			kept = append(kept, e)
		}
	}
	if len(kept) != 1 {
		t.Fatalf("events after prune = %+v", events)
	}
	audits, err := c.store.Audit(ctx, store.AuditFilter{Limit: 10})
	if err != nil || len(audits) != 1 || audits[0].Actor != "new" {
		t.Fatalf("audit after prune = %+v err=%v", audits, err)
	}
	// prune 事件已持久化且通过事件总线发布。
	events, _ = c.store.ListEvents(ctx, 10)
	foundPrune := false
	for _, e := range events {
		if e.Code == "maintenance.prune" {
			foundPrune = true
			if !strings.Contains(e.DetailJSON, `"events":1`) {
				t.Fatalf("prune event detail = %s", e.DetailJSON)
			}
		}
	}
	if !foundPrune {
		t.Fatalf("maintenance.prune event missing: %+v", events)
	}

	// 7 天内不回收；满 7 天后调用增量回收并推进时间戳。
	if err := c.maybeIncrementalVacuum(ctx); err != nil {
		t.Fatalf("early vacuum: %v", err)
	}
	// Start 未调用时 lastVacuum 为零：首次只初始化计时。
	first := c.LastVacuumAt()
	if !first.Equal(now) {
		t.Fatalf("initial vacuum timestamp = %v, want %v", first, now)
	}
	clk.Advance(7 * 24 * time.Hour)
	if err := c.maybeIncrementalVacuum(ctx); err != nil {
		t.Fatalf("weekly vacuum: %v", err)
	}
	if !c.LastVacuumAt().Equal(now.Add(7 * 24 * time.Hour)) {
		t.Fatalf("vacuum timestamp = %v", c.LastVacuumAt())
	}
}

func TestLastGoodWrittenOnApplyAndAutorateAndFallback(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(5000, 0).UTC()
	clk := clock.NewVirtual(base)
	dbPath := t.TempDir() + "/state.db"
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithSnapshot(autorateSnapshot(clk)))
	c, err := New(Options{DBPath: dbPath, DataPlane: dp, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	doc := testutil.Document()
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivatePolicy(ctx, doc.ID, 1); err != nil {
		t.Fatal(err)
	}
	lg, err := store.ReadLastGood(dbPath)
	if err != nil {
		t.Fatalf("LastGoodSnapshot: %v", err)
	}
	if lg.Generation != 1 || lg.PolicyID != doc.ID || lg.Revision != 1 || lg.Hash == "" {
		t.Fatalf("last_good = %+v", lg)
	}
	cfg, ok := lg.Configs["tuncake/wan0"]
	if !ok || cfg.Tuncake == nil || cfg.Tuncake.RateBits == 0 {
		t.Fatalf("last_good configs = %+v", lg.Configs)
	}
	if lg.CompiledAt.IsZero() {
		t.Fatal("compiled_at zero")
	}

	// autorate rate-only apply 成功后同步更新快照中的速率。
	if err := c.SetAutorate("wan0", "codel"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.stepAutorate(ctx); err != nil {
		t.Fatalf("stepAutorate: %v", err)
	}
	lg2, err := store.ReadLastGood(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if lg2.Configs["tuncake/wan0"].Tuncake.AutorateIngress == nil {
		t.Fatalf("autorate config not reflected in last_good: %+v", lg2.Configs)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// 破坏 SQLite 后重启：加载 last_good 进入 degraded_readonly，拒绝写 API。
	if err := os.WriteFile(dbPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	dp2 := testutil.NewFakeDataPlane("tuncake")
	fb, err := New(Options{DBPath: dbPath, DataPlane: dp2, Clock: clk})
	if err != nil {
		t.Fatalf("fallback New: %v", err)
	}
	defer fb.Close(ctx)
	if !fb.DegradedReadonly() {
		t.Fatal("controller not in degraded readonly mode")
	}
	rec := controlHandlerRequest(t, fb, http.MethodGet, "/v1/state")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"degraded_readonly"`) ||
		!strings.Contains(rec.Body.String(), `"policy_id":"fixture"`) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
	rec = controlHandlerRequest(t, fb, http.MethodGet, "/v1/readyz")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "degraded_readonly") {
		t.Fatalf("readyz = %d %s", rec.Code, rec.Body)
	}
	rec = controlHandlerRequest(t, fb, http.MethodGet, "/v1/policies")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fixture"`) {
		t.Fatalf("policies = %d %s", rec.Code, rec.Body)
	}
	rec = controlHandlerRequest(t, fb, http.MethodGet, "/v1/events")
	if rec.Code != http.StatusOK {
		t.Fatalf("events = %d %s", rec.Code, rec.Body)
	}
	// 携带合法文档的写请求验证在降级只读模式下被拒绝。
	docJSON := `{"apiVersion":"cake-control/v1","id":"new","name":"new","links":[{"link":"wan0","direction":"egress","rate":{"min_bps":1000000,"max_bps":10000000}}]}`
	req := newRequestBody(http.MethodPost, "/v1/policies", docJSON)
	rec = newRecorder(t, fb, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.degraded_readonly") {
		t.Fatalf("write in fallback = %d %s", rec.Code, rec.Body)
	}
	if len(dp2.Applied()) != 0 {
		t.Fatalf("fallback must not apply to dataplane: %+v", dp2.Applied())
	}
	if err := fb.Start(ctx); err != nil {
		t.Fatalf("fallback Start: %v", err)
	}
	if res, err := fb.pruneOnce(ctx); err != nil || res.Total() != 0 {
		t.Fatalf("fallback prune = %+v err=%v", res, err)
	}

	// 没有 last_good 时 New 仍显式失败。
	noGoodDir := t.TempDir()
	badDB := filepath.Join(noGoodDir, "state.db")
	if err := os.WriteFile(badDB, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{DBPath: badDB}); err == nil {
		t.Fatal("New without last_good should fail on corrupt DB")
	}
}

func newRequestBody(method, path, body string) *http.Request {
	req, _ := http.NewRequest(method, path, strings.NewReader(body))
	return req
}

func newRecorder(t *testing.T, c *Controller, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c.Handler("v", "c").ServeHTTP(rec, req)
	return rec
}

func TestStartRunsRetentionCleanupWithoutDataplane(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := clock.NewVirtual(now)
	dbPath := t.TempDir() + "/state.db"
	c, err := New(Options{
		DBPath:    dbPath,
		Clock:     clk,
		Retention: &RetentionPolicy{EventsDays: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if err := c.store.AppendEvent(ctx, store.Event{At: now.AddDate(0, 0, -2), Severity: "info", Code: "old", Message: "old"}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := c.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	events, err := c.store.ListEvents(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Code == "old" {
			t.Fatalf("startup retention did not prune old event: %+v", events)
		}
	}
	// 第二次 Start 不重复启动后台循环。
	if err := c.Start(runCtx); err != nil {
		t.Fatal(err)
	}
}

func TestFallbackNewReadsLastGoodWithoutStrictDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	lg := store.LastGood{
		Generation: 4, Hash: "h4", PolicyID: "home", Revision: 1,
		CompiledAt: time.Unix(1000, 0).UTC(),
		Configs:    map[string]dataplane.Config{"tuncake/wan0": {Link: "wan0", Direction: "egress"}},
	}
	if err := store.WriteLastGood(dbPath, lg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("fallback New: %v", err)
	}
	defer c.Close(ctx)
	if !c.DegradedReadonly() {
		t.Fatal("expected degraded readonly")
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/state")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"degraded_readonly"`) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body)
	}
}
