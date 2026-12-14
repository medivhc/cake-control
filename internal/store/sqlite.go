package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，见 docs/DESIGN.md §5.1

	"github.com/medivhc/cake-control/internal/policy"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// OpenOptions 控制 SQLite 连接。
type OpenOptions struct {
	Path     string
	ReadOnly bool
}

// SQLite 是 Store 的纯 Go 实现骨架。
type SQLite struct {
	db   *sql.DB
	path string
}

// Open 打开数据库并设置 WAL/foreign_keys/busy_timeout 等 PRAGMA。
// TODO(W-10): 写/读连接分离、BEGIN IMMEDIATE、NFS 检测与 last_good。
func Open(ctx context.Context, opts OpenOptions) (*SQLite, error) {
	if opts.Path == "" {
		return nil, errors.New("store: empty database path")
	}
	if !opts.ReadOnly {
		if dir := filepath.Dir(opts.Path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("store: create db dir: %w", err)
			}
		}
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if opts.ReadOnly {
		q.Set("mode", "ro")
	}
	dsn := "file:" + opts.Path + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return &SQLite{db: db, path: opts.Path}, nil
}

// Migrate 前向执行 embed.FS 中的迁移；重复执行幂等，checksum 不符时拒绝。
// TODO(W-10): 保留策略、备份与降级路径。
func (s *SQLite) Migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at_ms INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("store: list migrations: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		version, _, ok := parseMigrationName(filepath.Base(name))
		if !ok {
			return fmt.Errorf("store: bad migration name %q", name)
		}
		data, err := migrationFS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("store: read migration %s: %w", name, err)
		}
		sum := checksum(data)
		var existing string
		err = s.db.QueryRowContext(ctx,
			`SELECT checksum FROM schema_migrations WHERE version = ?`, version).Scan(&existing)
		switch {
		case err == nil:
			if existing != sum {
				return fmt.Errorf("store: migration %d checksum mismatch", version)
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("store: read migration state: %w", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(data)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: apply migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, name, checksum, applied_at_ms)
			 VALUES(?, ?, ?, unixepoch('subsec') * 1000)`, version, filepath.Base(name), sum); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: record migration %d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %d: %w", version, err)
		}
	}
	return nil
}

func parseMigrationName(name string) (int, string, bool) {
	stem := strings.TrimSuffix(name, ".sql")
	parts := strings.SplitN(stem, "_", 2)
	if len(parts) != 2 {
		return 0, "", false
	}
	v, err := strconv.Atoi(parts[0])
	if err != nil || v <= 0 {
		return 0, "", false
	}
	return v, parts[1], true
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// Close 关闭数据库。
func (s *SQLite) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Active 读取当前 desired/applied 状态。
// TODO(W-10): 查询 active_state 单行。
func (s *SQLite) Active(ctx context.Context) (ActiveState, error) {
	_ = ctx
	return ActiveState{}, ErrNotImplemented
}

// ListPolicies 列出策略。
// TODO(W-10)。
func (s *SQLite) ListPolicies(ctx context.Context, includeDeleted bool) ([]PolicySummary, error) {
	_, _ = ctx, includeDeleted
	return nil, ErrNotImplemented
}

// GetPolicy 读取策略元数据。
// TODO(W-10)。
func (s *SQLite) GetPolicy(ctx context.Context, id string) (PolicyRecord, error) {
	_, _ = ctx, id
	return PolicyRecord{}, ErrNotImplemented
}

// GetRevision 读取一份策略文档。
// TODO(W-10)。
func (s *SQLite) GetRevision(ctx context.Context, id string, rev int64) (policy.Document, error) {
	_, _, _ = ctx, id, rev
	return policy.Document{}, ErrNotImplemented
}

// ListRevisions 列出历史 revision。
// TODO(W-10)。
func (s *SQLite) ListRevisions(ctx context.Context, id string) ([]RevisionSummary, error) {
	_, _ = ctx, id
	return nil, ErrNotImplemented
}

// Audit 查询审计记录。
// TODO(W-10)。
func (s *SQLite) Audit(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	_, _ = ctx, filter
	return nil, ErrNotImplemented
}

// SaveAutorate 持久化 autorate 状态。
// TODO(W-10/W-12)。
func (s *SQLite) SaveAutorate(ctx context.Context, st AutorateState) error {
	_, _ = ctx, st
	return ErrNotImplemented
}

// AppendSample 追加 autorate 样本。
// TODO(W-10/W-12)。
func (s *SQLite) AppendSample(ctx context.Context, sample Sample) error {
	_, _ = ctx, sample
	return ErrNotImplemented
}

// AppendAudit 追加审计条目。
// TODO(W-10)。
func (s *SQLite) AppendAudit(ctx context.Context, e AuditEntry) error {
	_, _ = ctx, e
	return ErrNotImplemented
}

// AppendEvent 追加系统事件。
// TODO(W-10)。
func (s *SQLite) AppendEvent(ctx context.Context, e Event) error {
	_, _ = ctx, e
	return ErrNotImplemented
}

// Backup 使用 VACUUM INTO 生成一致性备份。
// TODO(W-10): 原子 rename、校验 checksum 与权限 0600。
func (s *SQLite) Backup(ctx context.Context, dst string) error {
	_, _ = ctx, dst
	return ErrNotImplemented
}
