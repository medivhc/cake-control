package store

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestMigrateWithReportFreshAndIdempotent(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	first, err := db.MigrateWithReport(ctx)
	if err != nil {
		t.Fatalf("first MigrateWithReport: %v", err)
	}
	if first.SchemaVersion != 1 || first.ExpectedSchemaVersion != 1 ||
		first.Migrations != 1 || first.AppliedMigrations != 1 {
		t.Fatalf("first report = %+v", first)
	}
	ready, err := db.CheckReady(ctx)
	if err != nil || !ready.Migrated || !ready.Writable {
		t.Fatalf("ready after migrate = %+v err=%v", ready, err)
	}
	second, err := db.MigrateWithReport(ctx)
	if err != nil {
		t.Fatalf("second MigrateWithReport: %v", err)
	}
	if second.SchemaVersion != 1 || second.ExpectedSchemaVersion != 1 ||
		second.Migrations != 1 || second.AppliedMigrations != 0 {
		t.Fatalf("second report = %+v", second)
	}
}

func TestMigrateWithReportConcurrentSerialized(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	reports := make([]MigrationReport, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range reports {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			reports[i], errs[i] = db.MigrateWithReport(ctx)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d err = %v", i, err)
		}
	}
	if reports[0].AppliedMigrations+reports[1].AppliedMigrations != 1 {
		t.Fatalf("applied sum = %d reports=%+v", reports[0].AppliedMigrations+reports[1].AppliedMigrations, reports)
	}
}

func TestMigrateWithReportRejectsChecksumMismatch(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.MigrateWithReport(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE schema_migrations SET checksum = 'tampered' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	rep, err := db.MigrateWithReport(ctx)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("checksum mismatch err = %v report=%+v", err, rep)
	}
	if rep.AppliedMigrations != 0 || rep.ExpectedSchemaVersion != 1 {
		t.Fatalf("partial report = %+v", rep)
	}
}
