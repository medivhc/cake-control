package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
)

func TestMigrateEnablesIncrementalAutoVacuum(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)
	var mode int
	if err := db.db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 2 {
		t.Fatalf("auto_vacuum = %d, want 2 (incremental)", mode)
	}
	if err := db.IncrementalVacuum(ctx); err != nil {
		t.Fatalf("IncrementalVacuum: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.IncrementalVacuum(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled vacuum err = %v", err)
	}
}

func TestBackupVerifyAndRejectCorruption(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)
	if _, err := db.SaveRevision(ctx, testDocument("home"), "alice"); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "backup.db")
	if err := db.Backup(ctx, dst); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 0600", st.Mode().Perm())
	}
	info, err := VerifyBackup(ctx, dst)
	if err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if info.SchemaVersion != 1 || info.Migrations != 1 || info.SizeBytes != st.Size() || len(info.SHA256) != 64 {
		t.Fatalf("backup info = %+v", info)
	}

	// 恢复校验能打开备份并读取策略数据。
	restored, err := Open(ctx, OpenOptions{Path: dst, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.GetPolicy(ctx, "home"); err != nil {
		t.Fatalf("read restored policy: %v", err)
	}
	_ = restored.Close()

	if _, err := VerifyBackup(ctx, ""); err == nil {
		t.Fatal("empty path must fail")
	}
	if _, err := VerifyBackup(ctx, filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("missing file must fail")
	}
	empty := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(ctx, empty); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty backup err = %v", err)
	}

	// 篡改备份的 schema_migrations checksum 必须被拒绝。
	bad := filepath.Join(t.TempDir(), "tampered.db")
	if err := db.Backup(ctx, bad); err != nil {
		t.Fatal(err)
	}
	tampered, err := Open(ctx, OpenOptions{Path: bad})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tampered.db.ExecContext(ctx, `UPDATE schema_migrations SET checksum = 'bad' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	_ = tampered.Close()
	if _, err := VerifyBackup(ctx, bad); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("tampered backup err = %v", err)
	}
	if err := db.Backup(ctx, ""); err == nil {
		t.Fatal("empty backup destination must fail")
	}
	// 目标为已存在目录时失败且不留下 tmp 文件。
	dirDst := t.TempDir()
	if err := db.Backup(ctx, dirDst); err == nil {
		t.Fatal("backup into directory should fail")
	}
}

func TestLastGoodAtomicWriteReadAndFallbackStore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	lg := LastGood{
		Generation: 7,
		Hash:       "hash7",
		PolicyID:   "home",
		Revision:   3,
		CompiledAt: now,
		Configs: map[string]dataplane.Config{
			"tuncake/wan0": {Link: "wan0", Direction: "egress", Tuncake: &dataplane.TuncakeConfig{RateBits: 123}},
		},
	}
	if err := WriteLastGood(dbPath, lg); err != nil {
		t.Fatalf("WriteLastGood: %v", err)
	}
	got, err := ReadLastGood(dbPath)
	if err != nil {
		t.Fatalf("ReadLastGood: %v", err)
	}
	if got.Generation != 7 || got.PolicyID != "home" || got.Configs["tuncake/wan0"].Tuncake.RateBits != 123 {
		t.Fatalf("last_good = %+v", got)
	}
	info, err := os.Stat(LastGoodPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("last_good mode = %o", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary last_good file left behind: %s", e.Name())
		}
	}

	if err := WriteLastGood(dbPath, LastGood{}); err == nil {
		t.Fatal("invalid last_good must be rejected")
	}
	badPath := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(LastGoodPath(badPath), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLastGood(badPath); err == nil {
		t.Fatal("corrupt last_good must fail")
	}

	st := NewLastGoodStore(lg, "db corrupt")
	active, err := st.Active(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != StatusDegradedReadonly || active.Generation != 7 || active.PolicyID != "home" {
		t.Fatalf("fallback active = %+v", active)
	}
	if _, err := st.ListPolicies(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if events, err := st.ListEvents(context.Background(), 10); err != nil || len(events) != 0 {
		t.Fatalf("fallback events = %v err=%v", events, err)
	}
	if audits, err := st.Audit(context.Background(), AuditFilter{}); err != nil || len(audits) != 0 {
		t.Fatalf("fallback audit = %v err=%v", audits, err)
	}
	if _, err := st.GetRevision(context.Background(), "home", 3); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("fallback GetRevision err = %v", err)
	}
	if _, err := st.SaveRevision(context.Background(), testDocument("home"), "a"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("fallback SaveRevision err = %v", err)
	}
	if err := st.AppendEvent(context.Background(), Event{}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("fallback AppendEvent err = %v", err)
	}
	if err := st.Backup(context.Background(), "x"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("fallback Backup err = %v", err)
	}
	if st.LastGoodGeneration() != 7 {
		t.Fatalf("LastGoodGeneration = %d", st.LastGoodGeneration())
	}
}
