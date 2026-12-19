package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
)

// Readiness 是 SQLite 就绪探测结果（DESIGN §11.2）。
// Migrated 要求嵌入的迁移全部登记且 checksum 一致；Writable 通过一次
// BEGIN IMMEDIATE 写事务后回滚验证，不留下探测数据。
type Readiness struct {
	Writable              bool
	Migrated              bool
	SchemaVersion         int
	ExpectedSchemaVersion int
}

// ReadyChecker 是 Store 的可选就绪探测接口；server 做联合健康检查时使用。
// 不把探测方法加入 Store 接口，保持既有 Store 替身与 W-10 契约兼容。
type ReadyChecker interface {
	CheckReady(ctx context.Context) (Readiness, error)
}

type expectedMigration struct {
	version  int
	name     string
	checksum string
}

func expectedMigrations() ([]expectedMigration, error) {
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("store: list migrations: %w", err)
	}
	sort.Strings(names)
	out := make([]expectedMigration, 0, len(names))
	for _, name := range names {
		version, _, ok := parseMigrationName(filepath.Base(name))
		if !ok {
			return nil, fmt.Errorf("store: bad migration name %q", name)
		}
		data, err := migrationFS.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("store: read migration %s: %w", name, err)
		}
		out = append(out, expectedMigration{version: version, name: filepath.Base(name), checksum: checksum(data)})
	}
	return out, nil
}

// CheckReady 验证迁移完整且数据库可写；任一失败都返回错误并保留已探测字段。
func (s *SQLite) CheckReady(ctx context.Context) (Readiness, error) {
	var out Readiness
	expected, err := expectedMigrations()
	if err != nil {
		return out, err
	}
	if len(expected) > 0 {
		out.ExpectedSchemaVersion = expected[len(expected)-1].version
	}

	var migrateErr error
	if len(expected) == 0 {
		out.Migrated = true
	} else {
		rows, err := s.db.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
		if err != nil {
			migrateErr = fmt.Errorf("migrations unreadable: %w", err)
		} else {
			got := make(map[int]string)
			for rows.Next() {
				var version int
				var sum string
				if err := rows.Scan(&version, &sum); err != nil {
					migrateErr = fmt.Errorf("migrations unreadable: %w", err)
					break
				}
				got[version] = sum
				if version > out.SchemaVersion {
					out.SchemaVersion = version
				}
			}
			if err := rows.Err(); err != nil && migrateErr == nil {
				migrateErr = fmt.Errorf("migrations unreadable: %w", err)
			}
			if err := rows.Close(); err != nil && migrateErr == nil {
				migrateErr = fmt.Errorf("migrations close: %w", err)
			}
			if migrateErr == nil {
				complete := len(got) == len(expected)
				for _, want := range expected {
					gotSum, ok := got[want.version]
					if !ok {
						complete = false
						migrateErr = fmt.Errorf("migration %d (%s) is not applied", want.version, want.name)
						break
					}
					if gotSum != want.checksum {
						complete = false
						migrateErr = fmt.Errorf("migration %d (%s) checksum mismatch", want.version, want.name)
						break
					}
				}
				if migrateErr == nil && !complete {
					migrateErr = fmt.Errorf("migrations incomplete: got %d rows, want %d", len(got), len(expected))
				}
				out.Migrated = migrateErr == nil
			}
		}
	}

	var writableErr error
	conn, err := s.db.Conn(ctx)
	if err != nil {
		writableErr = fmt.Errorf("write probe acquire connection: %w", err)
	} else {
		func() {
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				writableErr = fmt.Errorf("write probe begin: %w", err)
				return
			}
			// active_state 由迁移常量单行初始化；无副作用 UPDATE 验证写锁与
			// 页面可写，随后显式回滚，不改变任何持久状态。
			res, err := conn.ExecContext(ctx, `UPDATE active_state
				SET updated_at_ms = updated_at_ms WHERE singleton = 1`)
			if err != nil {
				_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
				writableErr = fmt.Errorf("write probe update: %w", err)
				return
			}
			if n, _ := res.RowsAffected(); n != 1 {
				_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
				writableErr = fmt.Errorf("write probe: active_state row missing")
				return
			}
			if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				writableErr = fmt.Errorf("write probe rollback: %w", err)
				return
			}
			out.Writable = true
		}()
	}

	if migrateErr != nil && writableErr != nil {
		return out, errors.Join(migrateErr, writableErr)
	}
	if migrateErr != nil {
		return out, migrateErr
	}
	return out, writableErr
}
