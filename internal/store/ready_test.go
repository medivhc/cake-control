package store

import (
	"context"
	"strings"
	"testing"
)

func TestCheckReadyAfterMigrateAndNoSideEffects(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := db.CheckReady(ctx)
	if err != nil {
		t.Fatalf("CheckReady: %v (%+v)", err, ready)
	}
	if !ready.Writable || !ready.Migrated || ready.SchemaVersion != 1 || ready.ExpectedSchemaVersion != 1 {
		t.Fatalf("readiness = %+v", ready)
	}
	after, err := db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) || after.Status != before.Status {
		t.Fatalf("write probe mutated active_state: before=%+v after=%+v", before, after)
	}
	var events int
	if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("write probe left %d events", events)
	}
}

func TestCheckReadyDetectsMissingMigrations(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ready, err := db.CheckReady(ctx)
	if err == nil || ready.Migrated {
		t.Fatalf("unmigrated db: ready=%+v err=%v", ready, err)
	}
	if !strings.Contains(err.Error(), "schema_migrations") {
		t.Fatalf("err = %v", err)
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	ready, err = db.CheckReady(ctx)
	if err == nil || ready.Migrated || !strings.Contains(err.Error(), "not applied") {
		t.Fatalf("missing row: ready=%+v err=%v", ready, err)
	}
}

func TestCheckReadyDetectsChecksumAndUnexpectedMigrations(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE schema_migrations SET checksum = 'tampered' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	ready, err := db.CheckReady(ctx)
	if err == nil || ready.Migrated || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("checksum: ready=%+v err=%v", ready, err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE schema_migrations SET checksum = ? WHERE version = 1`,
		checksumMustRead(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, checksum, applied_at_ms)
		VALUES(99, '0099_future.sql', 'future', 0)`); err != nil {
		t.Fatal(err)
	}
	ready, err = db.CheckReady(ctx)
	if err == nil || ready.Migrated {
		t.Fatalf("future migration: ready=%+v err=%v", ready, err)
	}
}

func checksumMustRead(t *testing.T) string {
	t.Helper()
	data, err := migrationFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	return checksum(data)
}

func TestCheckReadyReadOnlyAndClosedDatabase(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/state.db"
	db, err := Open(ctx, OpenOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	closedReady, closedErr := db.CheckReady(ctx)
	if closedErr == nil || closedReady.Writable {
		t.Fatalf("closed database: ready=%+v err=%v", closedReady, closedErr)
	}

	ro, err := Open(ctx, OpenOptions{Path: path, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ready, err := ro.CheckReady(ctx)
	if err == nil || ready.Writable {
		t.Fatalf("read-only database: ready=%+v err=%v", ready, err)
	}
	if !ready.Migrated {
		t.Fatalf("read-only migrations should still be readable: %+v", ready)
	}
}
