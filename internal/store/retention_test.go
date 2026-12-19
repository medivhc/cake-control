package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPruneRemovesExpiredRowsAndKeepsPolicies(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	doc := testDocument("home")
	if _, err := db.SaveRevision(ctx, doc, "alice"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.AppendAudit(ctx, AuditEntry{
			At: now.AddDate(0, 0, -182), Actor: "old", Action: "test",
			ObjectType: "policy", ObjectID: "home",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AppendAudit(ctx, AuditEntry{
		At: now.AddDate(0, 0, -178), Actor: "new", Action: "test",
		ObjectType: "policy", ObjectID: "home",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.AppendEvent(ctx, Event{
			At: now.AddDate(0, 0, -32), Severity: "info", Code: "old.event", Message: "old",
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendSample(ctx, Sample{
			LinkID: "wan0", At: now.AddDate(0, 0, -9), RateBps: 1, State: "init",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AppendEvent(ctx, Event{
		At: now.AddDate(0, 0, -28), Severity: "info", Code: "new.event", Message: "new",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendSample(ctx, Sample{
		LinkID: "wan0", At: now.AddDate(0, 0, -5), RateBps: 2, State: "codel",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		at := now.AddDate(0, 0, -92).UnixMilli()
		if _, err := db.db.ExecContext(ctx, `INSERT INTO telemetry_rollup
			(bucket_ms, link_id, tin, bytes, packets, drops, ecn_marks, base_delay_ns, peak_delay_ns, rate_bps)
			VALUES(?,?,?,?,?,?,?,?,?,?)`, at+int64(i), "wan0", 0, 1, 1, 0, 0, 0, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO telemetry_rollup
		(bucket_ms, link_id, tin, bytes, packets, drops, ecn_marks, base_delay_ns, peak_delay_ns, rate_bps)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, now.AddDate(0, 0, -88).UnixMilli(), "wan0", 0, 2, 2, 0, 0, 0, 0, 1); err != nil {
		t.Fatal(err)
	}

	res, err := db.Prune(ctx, now, RetentionPolicy{
		AuditDays: 180, EventsDays: 30, SamplesDays: 7, TelemetryDays: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	// SaveRevision adds one old audit row (real clock << 2030), plus two old manual rows.
	if res.AuditEntries != 3 || res.Events != 2 || res.AutorateSamples != 2 ||
		res.TelemetryRollups != 2 || res.Total() != 9 {
		t.Fatalf("prune result = %+v", res)
	}
	assertCount(t, db, "audit_log", 1)
	assertCount(t, db, "events", 1)
	assertCount(t, db, "autorate_samples", 1)
	assertCount(t, db, "telemetry_rollup", 1)
	assertCount(t, db, "policy_versions", 1)
	assertCount(t, db, "active_state", 1)
	events, err := db.ListEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Code != "new.event" {
		t.Fatalf("events after prune = %+v err=%v", events, err)
	}
	audits, err := db.Audit(ctx, AuditFilter{Limit: 10})
	if err != nil || len(audits) != 1 || audits[0].Actor != "new" {
		t.Fatalf("audit after prune = %+v err=%v", audits, err)
	}
}

func assertCount(t *testing.T, db *SQLite, table string, want int) {
	t.Helper()
	var got int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s count = %d, want %d", table, got, want)
	}
}

func TestPruneBatchesMoreThanOneThousandRows(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	oldMS := now.AddDate(0, 0, -31).UnixMilli()
	newMS := now.AddDate(0, 0, -1).UnixMilli()
	const oldRows = 1205
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events
		(ts_ms, severity, code, message, link_id, detail_json) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < oldRows; i++ {
		if _, err := stmt.ExecContext(ctx, oldMS+int64(i), "info", "old", "old", nil, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stmt.ExecContext(ctx, newMS, "info", "new", "new", nil, "{}"); err != nil {
		t.Fatal(err)
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	res, err := db.Prune(ctx, now, RetentionPolicy{EventsDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != oldRows || res.Total() != oldRows {
		t.Fatalf("batch prune result = %+v, want %d events", res, oldRows)
	}
	assertCount(t, db, "events", 1)
}

func TestPruneSkipsZeroDaysAndValidatesContext(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := db.AppendEvent(ctx, Event{At: now.AddDate(0, 0, -100), Severity: "info", Code: "keep"}); err != nil {
		t.Fatal(err)
	}
	res, err := db.Prune(ctx, now, RetentionPolicy{EventsDays: 0, AuditDays: -1})
	if err != nil || res.Total() != 0 {
		t.Fatalf("zero-day prune = %+v err=%v", res, err)
	}
	assertCount(t, db, "events", 1)
	if _, err := db.Prune(ctx, time.Time{}, RetentionPolicy{EventsDays: 1}); err == nil {
		t.Fatal("zero now must be rejected")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.Prune(canceled, now, RetentionPolicy{EventsDays: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled prune err = %v", err)
	}
	assertCount(t, db, "events", 1)
}
