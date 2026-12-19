package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const retentionBatchSize = 1000

// RetentionPolicy 是本地历史数据保留天数（DESIGN §5.2）。
// <=0 表示跳过对应表；上层配置解析负责把 0 替换为内置默认值。
type RetentionPolicy struct {
	AuditDays     int
	EventsDays    int
	SamplesDays   int
	TelemetryDays int
}

// VacuumRunner 是可选的空间回收能力；不改变既有 Store 接口。
type VacuumRunner interface {
	IncrementalVacuum(ctx context.Context) error
}

// PruneResult 是单次保留清理删除的行数。
type PruneResult struct {
	AuditEntries     int64 `json:"audit_log"`
	Events           int64 `json:"events"`
	AutorateSamples  int64 `json:"autorate_samples"`
	TelemetryRollups int64 `json:"telemetry_rollups"`
}

// Total 返回本次清理删除的总行数。
func (r PruneResult) Total() int64 {
	return r.AuditEntries + r.Events + r.AutorateSamples + r.TelemetryRollups
}

// RetentionPruner 是 SQLite 的可选保留清理能力；不改变既有 Store 接口。
type RetentionPruner interface {
	Prune(ctx context.Context, now time.Time, policy RetentionPolicy) (PruneResult, error)
}

// Prune 分批删除超过保留期的 audit_log/events/autorate_samples/
// telemetry_rollup 行（每批最多 1000 行，独立提交，避免长事务）。
// 策略历史 policy_versions 永久保留；now 必须非零，防止误删全部历史。
func (s *SQLite) Prune(ctx context.Context, now time.Time, policy RetentionPolicy) (PruneResult, error) {
	var out PruneResult
	if now.IsZero() {
		return out, errors.New("store: prune requires non-zero time")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	steps := []struct {
		table  string
		column string
		days   int
		target *int64
	}{
		{"audit_log", "ts_ms", policy.AuditDays, &out.AuditEntries},
		{"events", "ts_ms", policy.EventsDays, &out.Events},
		{"autorate_samples", "ts_ms", policy.SamplesDays, &out.AutorateSamples},
		{"telemetry_rollup", "bucket_ms", policy.TelemetryDays, &out.TelemetryRollups},
	}
	for _, step := range steps {
		if step.days <= 0 {
			continue
		}
		cutoff := now.AddDate(0, 0, -step.days).UnixMilli()
		n, err := s.pruneTable(ctx, step.table, step.column, cutoff)
		*step.target = n
		if err != nil {
			return out, fmt.Errorf("store: prune %s: %w", step.table, err)
		}
	}
	return out, nil
}

func (s *SQLite) pruneTable(ctx context.Context, table, column string, cutoffMS int64) (int64, error) {
	var total int64
	query := fmt.Sprintf(`DELETE FROM %s WHERE rowid IN (
		SELECT rowid FROM %s WHERE %s < ? ORDER BY %s, rowid LIMIT ?)`,
		table, table, column, column)
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res, err := s.db.ExecContext(ctx, query, cutoffMS, retentionBatchSize)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionBatchSize {
			return total, nil
		}
	}
}

// IncrementalVacuum 执行 SQLite 增量空间回收（DESIGN §5.2）。
// 迁移阶段已把新库切换为 auto_vacuum=INCREMENTAL 并整理旧库；
// 这里每次回收少量空闲页，避免一次性 VACUUM 长事务。
func (s *SQLite) IncrementalVacuum(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire vacuum connection: %w", err)
	}
	defer conn.Close()
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return fmt.Errorf("store: read auto_vacuum: %w", err)
	}
	if mode != 2 {
		return fmt.Errorf("store: auto_vacuum mode is %d, want incremental (2)", mode)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA incremental_vacuum(64)`); err != nil {
		return fmt.Errorf("store: incremental vacuum: %w", err)
	}
	return nil
}
