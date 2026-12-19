package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，见 docs/DESIGN.md §5.1

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/audit"
	"github.com/medivhc/cake-control/internal/policy"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// OpenOptions 控制 SQLite 连接。
type OpenOptions struct {
	Path     string
	ReadOnly bool
}

// SQLite 是 Store 的纯 Go 实现。
type SQLite struct {
	db        *sql.DB
	path      string
	migrateMu sync.Mutex
}

// MigrationReport 是一次前向迁移执行的结果（W-21）。
// AppliedMigrations 只统计本次调用新应用的迁移；重复调用为 0。
type MigrationReport struct {
	SchemaVersion         int
	ExpectedSchemaVersion int
	Migrations            int
	AppliedMigrations     int
}

// MigrationReporter 是可选接口：SQLite 通过它返回精确的迁移计数；
// 不加入 Store 接口以保持既有 Store 替身兼容。
type MigrationReporter interface {
	MigrateWithReport(ctx context.Context) (MigrationReport, error)
}

// Open 打开数据库并设置 WAL/foreign_keys/busy_timeout 等 PRAGMA。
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
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	if !opts.ReadOnly {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "wal_autocheckpoint(1000)")
	} else {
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
func (s *SQLite) Migrate(ctx context.Context) error {
	_, err := s.MigrateWithReport(ctx)
	return err
}

// MigrateWithReport 与 Migrate 相同，但返回本次新应用的迁移数量与 schema
// 版本。migrateMu 串行化同一进程内的在线迁移调用，避免并发请求重复执行
// 0001 等非幂等 DDL；跨进程并发仍由 SQLite 锁与 busy_timeout 约束。
func (s *SQLite) MigrateWithReport(ctx context.Context) (MigrationReport, error) {
	var report MigrationReport
	s.migrateMu.Lock()
	defer s.migrateMu.Unlock()

	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at_ms INTEGER NOT NULL
	)`); err != nil {
		return report, fmt.Errorf("store: create schema_migrations: %w", err)
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return report, fmt.Errorf("store: list migrations: %w", err)
	}
	sort.Strings(names)
	report.Migrations = len(names)
	for _, name := range names {
		version, _, ok := parseMigrationName(filepath.Base(name))
		if !ok {
			return report, fmt.Errorf("store: bad migration name %q", name)
		}
		if version > report.ExpectedSchemaVersion {
			report.ExpectedSchemaVersion = version
		}
		data, err := migrationFS.ReadFile(name)
		if err != nil {
			return report, fmt.Errorf("store: read migration %s: %w", name, err)
		}
		sum := checksum(data)
		var existing string
		err = s.db.QueryRowContext(ctx,
			`SELECT checksum FROM schema_migrations WHERE version = ?`, version).Scan(&existing)
		switch {
		case err == nil:
			if existing != sum {
				return report, fmt.Errorf("store: migration %d checksum mismatch", version)
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return report, fmt.Errorf("store: read migration state: %w", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return report, fmt.Errorf("store: begin migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(data)); err != nil {
			_ = tx.Rollback()
			return report, fmt.Errorf("store: apply migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, name, checksum, applied_at_ms)
			 VALUES(?, ?, ?, ?)`, version, filepath.Base(name), sum, nowMS()); err != nil {
			_ = tx.Rollback()
			return report, fmt.Errorf("store: record migration %d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return report, fmt.Errorf("store: commit migration %d: %w", version, err)
		}
		report.AppliedMigrations++
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&report.SchemaVersion); err != nil {
		return report, fmt.Errorf("store: read schema version: %w", err)
	}
	if err := s.ensureIncrementalAutoVacuum(ctx); err != nil {
		return report, err
	}
	return report, nil
}

// ensureIncrementalAutoVacuum 把新库或旧库切换为 auto_vacuum=INCREMENTAL。
// SQLite 只在 VACUUM 时真正重建页面布局，因此旧库升级会执行一次 VACUUM；
// 迁移本身保持幂等，已是 incremental 的库不会重复 VACUUM。
func (s *SQLite) ensureIncrementalAutoVacuum(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire auto_vacuum connection: %w", err)
	}
	defer conn.Close()
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return fmt.Errorf("store: read auto_vacuum: %w", err)
	}
	if mode == 2 {
		return nil
	}
	// PRAGMA auto_vacuum 是每连接设置，必须与 VACUUM 在同一连接执行才能生效。
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return fmt.Errorf("store: set auto_vacuum incremental: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("store: rewrite for auto_vacuum incremental: %w", err)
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
func (s *SQLite) Active(ctx context.Context) (ActiveState, error) {
	var (
		st        ActiveState
		policyID  sql.NullString
		revision  sql.NullInt64
		updatedMS int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT generation, policy_id, revision, desired_hash,
		applied_hash, applied_generation, status, last_error, updated_at_ms
		FROM active_state WHERE singleton = 1`).Scan(
		&st.Generation, &policyID, &revision, &st.DesiredHash,
		&st.AppliedHash, &st.AppliedGeneration, &st.Status, &st.LastError, &updatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return ActiveState{}, ErrNotFound
	}
	if err != nil {
		return ActiveState{}, fmt.Errorf("store: read active state: %w", err)
	}
	if policyID.Valid {
		st.PolicyID = policyID.String
	}
	if revision.Valid {
		st.Revision = revision.Int64
	}
	st.UpdatedAt = fromMS(updatedMS)
	return st, nil
}

// ListPolicies 列出策略。
func (s *SQLite) ListPolicies(ctx context.Context, includeDeleted bool) ([]PolicySummary, error) {
	q := `SELECT id, name, priority, enabled, latest_revision, created_at_ms, updated_at_ms
		FROM policies`
	if !includeDeleted {
		q += ` WHERE deleted_at_ms IS NULL`
	}
	q += ` ORDER BY priority DESC, id ASC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: list policies: %w", err)
	}
	defer rows.Close()
	var out []PolicySummary
	for rows.Next() {
		var (
			p         PolicySummary
			enabled   int
			createdMS int64
			updatedMS int64
		)
		if err := rows.Scan(&p.ID, &p.Name, &p.Priority, &enabled, &p.LatestRevision, &createdMS, &updatedMS); err != nil {
			return nil, err
		}
		p.Enabled = enabled != 0
		p.CreatedAt = fromMS(createdMS)
		p.UpdatedAt = fromMS(updatedMS)
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPolicy 读取策略元数据。
func (s *SQLite) GetPolicy(ctx context.Context, id string) (PolicyRecord, error) {
	var (
		p           PolicyRecord
		enabled     int
		createdMS   int64
		updatedMS   int64
		description string
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, name, description, priority, enabled,
		latest_revision, created_at_ms, updated_at_ms FROM policies
		WHERE id = ? AND deleted_at_ms IS NULL`, id).Scan(
		&p.ID, &p.Name, &description, &p.Priority, &enabled,
		&p.LatestRevision, &createdMS, &updatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return PolicyRecord{}, ErrNotFound
	}
	if err != nil {
		return PolicyRecord{}, fmt.Errorf("store: get policy: %w", err)
	}
	p.Description = description
	p.Enabled = enabled != 0
	p.CreatedAt = fromMS(createdMS)
	p.UpdatedAt = fromMS(updatedMS)
	return p, nil
}

// GetRevision 读取一份策略文档。
func (s *SQLite) GetRevision(ctx context.Context, id string, rev int64) (policy.Document, error) {
	var documentJSON string
	err := s.db.QueryRowContext(ctx,
		`SELECT document_json FROM policy_versions WHERE policy_id = ? AND revision = ?`,
		id, rev).Scan(&documentJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return policy.Document{}, ErrNotFound
	}
	if err != nil {
		return policy.Document{}, fmt.Errorf("store: get revision: %w", err)
	}
	doc, err := apiv1.DecodeDocument([]byte(documentJSON))
	if err != nil {
		return policy.Document{}, fmt.Errorf("store: decode revision: %w", err)
	}
	return doc, nil
}

// ListRevisions 列出历史 revision。
func (s *SQLite) ListRevisions(ctx context.Context, id string) ([]RevisionSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT revision, document_hash, created_by, created_at_ms
		FROM policy_versions WHERE policy_id = ? ORDER BY revision DESC`, id)
	if err != nil {
		return nil, fmt.Errorf("store: list revisions: %w", err)
	}
	defer rows.Close()
	var out []RevisionSummary
	for rows.Next() {
		var (
			r         RevisionSummary
			createdMS int64
		)
		if err := rows.Scan(&r.Revision, &r.Hash, &r.CreatedBy, &createdMS); err != nil {
			return nil, err
		}
		r.CreatedAt = fromMS(createdMS)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Audit 查询审计记录。
func (s *SQLite) Audit(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	q := `SELECT id, ts_ms, actor, action, object_type, object_id, revision, generation,
		request_id, result, detail_json, prev_hash, hash FROM audit_log WHERE 1=1`
	var args []any
	if filter.Actor != "" {
		q += ` AND actor = ?`
		args = append(args, filter.Actor)
	}
	if filter.Action != "" {
		q += ` AND action = ?`
		args = append(args, filter.Action)
	}
	if filter.ObjectType != "" {
		q += ` AND object_type = ?`
		args = append(args, filter.ObjectType)
	}
	if filter.ObjectID != "" {
		q += ` AND object_id = ?`
		args = append(args, filter.ObjectID)
	}
	if !filter.Since.IsZero() {
		q += ` AND ts_ms >= ?`
		args = append(args, filter.Since.UnixMilli())
	}
	if !filter.Until.IsZero() {
		q += ` AND ts_ms <= ?`
		args = append(args, filter.Until.UnixMilli())
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: audit query: %w", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var (
			e  AuditEntry
			ts int64
		)
		if err := rows.Scan(&e.ID, &ts, &e.Actor, &e.Action, &e.ObjectType, &e.ObjectID,
			&e.Revision, &e.Generation, &e.RequestID, &e.Result, &e.DetailJSON,
			&e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		e.At = fromMS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// SaveAutorate 持久化 autorate 状态。
func (s *SQLite) SaveAutorate(ctx context.Context, st AutorateState) error {
	if st.LinkID == "" {
		return errors.New("store: autorate link_id is required")
	}
	if st.UpdatedAt.IsZero() {
		st.UpdatedAt = time.Now()
	}
	if st.LastChange.IsZero() {
		st.LastChange = st.UpdatedAt
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO autorate_state
		(link_id, tin, mode, state, rate_bps, min_bps, max_bps, peak_bps,
		 base_delay_ns, peak_delay_ns, target_ns, interval_ns, last_change_ms, updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(link_id) DO UPDATE SET
		 tin=excluded.tin, mode=excluded.mode, state=excluded.state,
		 rate_bps=excluded.rate_bps, min_bps=excluded.min_bps, max_bps=excluded.max_bps,
		 peak_bps=excluded.peak_bps, base_delay_ns=excluded.base_delay_ns,
		 peak_delay_ns=excluded.peak_delay_ns, target_ns=excluded.target_ns,
		 interval_ns=excluded.interval_ns, last_change_ms=excluded.last_change_ms,
		 updated_at_ms=excluded.updated_at_ms`,
		st.LinkID, st.Tin, st.Mode, st.State, st.RateBps, st.MinBps, st.MaxBps, st.PeakBps,
		st.BaseDelayNS, st.PeakDelayNS, st.TargetNS, st.IntervalNS,
		st.LastChange.UnixMilli(), st.UpdatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("store: save autorate: %w", err)
	}
	return nil
}

// AppendSample 追加 autorate 样本。
func (s *SQLite) AppendSample(ctx context.Context, sample Sample) error {
	if sample.LinkID == "" {
		return errors.New("store: sample link_id is required")
	}
	if sample.At.IsZero() {
		sample.At = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO autorate_samples
		(link_id, ts_ms, rate_bps, peak_bps, base_delay_ns, peak_delay_ns, drops,
		 ecn_marks, backlog_bytes, state) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		sample.LinkID, sample.At.UnixMilli(), sample.RateBps, sample.PeakBps,
		sample.BaseDelayNS, sample.PeakDelayNS, sample.Drops, sample.ECNMarks,
		sample.BacklogBytes, sample.State)
	if err != nil {
		return fmt.Errorf("store: append sample: %w", err)
	}
	return nil
}

// AppendAudit 追加审计条目。
func (s *SQLite) AppendAudit(ctx context.Context, e AuditEntry) error {
	return s.withImmediateTx(ctx, func(tx dbtx) error {
		return appendAuditTx(ctx, tx, e)
	})
}

// AppendEvent 追加系统事件。
func (s *SQLite) AppendEvent(ctx context.Context, e Event) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if e.DetailJSON == "" {
		e.DetailJSON = "{}"
	}
	var link any
	if e.LinkID != "" {
		link = e.LinkID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO events
		(ts_ms, severity, code, message, link_id, detail_json) VALUES(?,?,?,?,?,?)`,
		e.At.UnixMilli(), e.Severity, e.Code, e.Message, link, e.DetailJSON)
	if err != nil {
		return fmt.Errorf("store: append event: %w", err)
	}
	return nil
}

// Backup 使用 VACUUM INTO 生成一致性备份，再原子 rename。
func (s *SQLite) Backup(ctx context.Context, dst string) error {
	if dst == "" {
		return errors.New("store: backup destination is required")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("store: create backup dir: %w", err)
	}
	tmp := dst + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	_ = os.Remove(tmp)
	quoted := strings.ReplaceAll(tmp, "'", "''")
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
		return fmt.Errorf("store: vacuum into: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: chmod backup: %w", err)
	}
	if err := fsyncFile(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: sync backup: %w", err)
	}
	if _, err := VerifyBackup(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: verify backup: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: rename backup: %w", err)
	}
	if err := fsyncDir(filepath.Dir(dst)); err != nil {
		return fmt.Errorf("store: sync backup directory: %w", err)
	}
	return nil
}

func nowMS() int64 { return time.Now().UnixMilli() }

func fromMS(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// dbtx is implemented by both *sql.DB and *sql.Conn.
type dbtx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// withImmediateTx runs fn inside BEGIN IMMEDIATE. The pool is limited to one
// connection, so the explicit transaction and all statements stay on one
// connection and cannot deadlock with a read upgrade.
func (s *SQLite) withImmediateTx(ctx context.Context, fn func(dbtx) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("store: begin immediate: %w", err)
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

func appendAuditTx(ctx context.Context, tx dbtx, e AuditEntry) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if e.Result == "" {
		e.Result = "ok"
	}
	if e.DetailJSON == "" {
		e.DetailJSON = "{}"
	}
	var prev string
	err := tx.QueryRowContext(ctx, `SELECT hash FROM audit_log ORDER BY id DESC LIMIT 1`).Scan(&prev)
	if errors.Is(err, sql.ErrNoRows) {
		prev = ""
	} else if err != nil {
		return fmt.Errorf("store: read audit tail: %w", err)
	}
	detail := map[string]string{}
	if err := json.Unmarshal([]byte(e.DetailJSON), &detail); err != nil {
		detail = map[string]string{"raw": e.DetailJSON}
	}
	entry := audit.NewChain(prev).Append(audit.Entry{
		At: e.At, Actor: e.Actor, Action: e.Action, ObjectType: e.ObjectType,
		ObjectID: e.ObjectID, Revision: e.Revision, Generation: e.Generation,
		RequestID: e.RequestID, Result: e.Result, Detail: detail,
	})
	// Persist the normalized detail map, not the caller's raw JSON, so a later
	// audit.VerifyChain can recompute exactly the same hash.
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("store: encode audit detail: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log
		(ts_ms, actor, action, object_type, object_id, revision, generation,
		 request_id, result, detail_json, prev_hash, hash) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		entry.At.UnixMilli(), entry.Actor, entry.Action, entry.ObjectType,
		entry.ObjectID, entry.Revision, entry.Generation, entry.RequestID,
		entry.Result, string(detailJSON), entry.PrevHash, entry.Hash)
	if err != nil {
		return fmt.Errorf("store: append audit: %w", err)
	}
	return nil
}

func normalizeEventLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

// ListEvents 返回最近事件，按 id 倒序。
func (s *SQLite) ListEvents(ctx context.Context, limit int) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, ts_ms, severity, code, message,
		COALESCE(link_id, ''), detail_json FROM events ORDER BY id DESC LIMIT ?`,
		normalizeEventLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var (
			e  Event
			ts int64
		)
		if err := rows.Scan(&e.ID, &ts, &e.Severity, &e.Code, &e.Message, &e.LinkID, &e.DetailJSON); err != nil {
			return nil, err
		}
		e.At = fromMS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEventsAfter 返回 id 大于 afterID 的持久化事件，按 id 升序，最多 limit 条。
func (s *SQLite) ListEventsAfter(ctx context.Context, afterID int64, limit int) ([]Event, error) {
	if afterID < 0 {
		afterID = 0
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, ts_ms, severity, code, message,
		COALESCE(link_id, ''), detail_json FROM events WHERE id > ? ORDER BY id ASC LIMIT ?`,
		afterID, normalizeEventLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list events after %d: %w", afterID, err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var (
			e  Event
			ts int64
		)
		if err := rows.Scan(&e.ID, &ts, &e.Severity, &e.Code, &e.Message, &e.LinkID, &e.DetailJSON); err != nil {
			return nil, err
		}
		e.At = fromMS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListAutorate 返回所有已持久化的 autorate 状态。
func (s *SQLite) ListAutorate(ctx context.Context) ([]AutorateState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT link_id, tin, mode, state, rate_bps,
		min_bps, max_bps, peak_bps, base_delay_ns, peak_delay_ns, target_ns,
		interval_ns, last_change_ms, updated_at_ms FROM autorate_state ORDER BY link_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list autorate: %w", err)
	}
	defer rows.Close()
	var out []AutorateState
	for rows.Next() {
		var (
			st                AutorateState
			lastMS, updatedMS int64
		)
		if err := rows.Scan(&st.LinkID, &st.Tin, &st.Mode, &st.State, &st.RateBps,
			&st.MinBps, &st.MaxBps, &st.PeakBps, &st.BaseDelayNS, &st.PeakDelayNS,
			&st.TargetNS, &st.IntervalNS, &lastMS, &updatedMS); err != nil {
			return nil, err
		}
		st.LastChange = fromMS(lastMS)
		st.UpdatedAt = fromMS(updatedMS)
		out = append(out, st)
	}
	return out, rows.Err()
}
