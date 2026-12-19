package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/policy"
)

// SaveRevision 在单事务内写入 policy 元数据、revision、派生规则索引和审计。
// 见 docs/DESIGN.md §5.3：历史 revision 永不覆盖，latest_revision 单调递增。
func (s *SQLite) SaveRevision(ctx context.Context, doc policy.Document, actor string) (Revision, error) {
	if doc.ID == "" {
		return Revision{}, errors.New("store: policy id is required")
	}
	if doc.APIVersion != apiv1.APIVersion {
		return Revision{}, fmt.Errorf("store: apiVersion must be %q, got %q", apiv1.APIVersion, doc.APIVersion)
	}
	documentJSON, err := apiv1.EncodeDocument(doc)
	if err != nil {
		return Revision{}, fmt.Errorf("store: encode revision: %w", err)
	}
	hash := sha256Hex(documentJSON)
	now := time.Now()

	var rev Revision
	err = s.withImmediateTx(ctx, func(tx dbtx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO policies
			(id, name, description, priority, enabled, latest_revision,
			 created_at_ms, updated_at_ms, deleted_at_ms)
			VALUES(?,?,?,?,1,0,?,?,NULL)
			ON CONFLICT(id) DO UPDATE SET
			 name=excluded.name,
			 priority=excluded.priority,
			 updated_at_ms=excluded.updated_at_ms,
			 deleted_at_ms=NULL`,
			doc.ID, doc.Name, "", doc.Priority, now.UnixMilli(), now.UnixMilli()); err != nil {
			return fmt.Errorf("upsert policy: %w", err)
		}

		var next int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision), 0) + 1
			FROM policy_versions WHERE policy_id = ?`, doc.ID).Scan(&next); err != nil {
			return fmt.Errorf("next revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO policy_versions
			(policy_id, revision, schema_version, document_json, document_hash,
			 created_at_ms, created_by)
			VALUES(?,?,?,?,?,?,?)`,
			doc.ID, next, 1, string(documentJSON), hash, now.UnixMilli(), actor); err != nil {
			return fmt.Errorf("insert revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE policies SET latest_revision = ?, updated_at_ms = ? WHERE id = ?`,
			next, now.UnixMilli(), doc.ID); err != nil {
			return fmt.Errorf("update latest revision: %w", err)
		}
		for _, l := range doc.Links {
			if _, err := tx.ExecContext(ctx, `INSERT INTO links
				(id, name, role, direction, platform, iface, mtu, overhead, mpu,
				 enabled, created_at_ms, updated_at_ms)
				VALUES(?,?,?,?,?,?,?,?,?,1,?,?)
				ON CONFLICT(id) DO UPDATE SET
				 name=excluded.name, direction=excluded.direction,
				 overhead=excluded.overhead, mpu=excluded.mpu,
				 enabled=1, updated_at_ms=excluded.updated_at_ms`,
				l.Link, l.Link, "logical", string(l.Direction), "unknown", "", 1500,
				l.Shaper.Overhead, l.Shaper.MPU, now.UnixMilli(), now.UnixMilli()); err != nil {
				return fmt.Errorf("upsert link %q: %w", l.Link, err)
			}
		}
		if err := insertRuleIndex(ctx, tx, doc, next); err != nil {
			return err
		}
		if err := appendAuditTx(ctx, tx, AuditEntry{
			At:         now,
			Actor:      actor,
			Action:     "policy.save",
			ObjectType: "policy",
			ObjectID:   doc.ID,
			Revision:   next,
			Result:     "ok",
			DetailJSON: detailJSON(map[string]string{"hash": hash}),
		}); err != nil {
			return err
		}
		rev = Revision{PolicyID: doc.ID, Revision: next, Hash: hash, CreatedAt: now}
		return nil
	})
	if err != nil {
		return Revision{}, fmt.Errorf("store: save revision: %w", err)
	}
	return rev, nil
}

// insertRuleIndex 把规则写成 (priority DESC, seq ASC) 可读的索引行。
// seq 保留作者顺序，用于同一 priority 下的稳定比较。
func insertRuleIndex(ctx context.Context, tx dbtx, doc policy.Document, rev int64) error {
	for seq, r := range doc.Rules {
		enabled := 1
		if r.Enabled != nil && !*r.Enabled {
			enabled = 0
		}
		matchJSON, err := apiv1.CanonicalJSON(r.Match)
		if err != nil {
			return fmt.Errorf("encode rule %q match: %w", r.ID, err)
		}
		actionJSON, err := apiv1.CanonicalJSON(r.Action)
		if err != nil {
			return fmt.Errorf("encode rule %q action: %w", r.ID, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rules
			(policy_id, revision, seq, rule_id, priority, enabled,
			 match_kind, match_json, action_json)
			VALUES(?,?,?,?,?,?,?,?,?)`,
			doc.ID, rev, seq, r.ID, r.Priority, enabled,
			matchKind(r.Match), string(matchJSON), string(actionJSON)); err != nil {
			return fmt.Errorf("insert rule %q: %w", r.ID, err)
		}
	}
	return nil
}

func matchKind(m policy.Match) string {
	kinds := make([]string, 0, 7)
	if len(m.Apps) > 0 {
		kinds = append(kinds, "apps")
	}
	if len(m.Domains) > 0 {
		kinds = append(kinds, "domains")
	}
	if len(m.CIDRs) > 0 {
		kinds = append(kinds, "cidrs")
	}
	if len(m.Ports) > 0 {
		kinds = append(kinds, "ports")
	}
	if len(m.Protocols) > 0 {
		kinds = append(kinds, "protocols")
	}
	if len(m.DSCP) > 0 {
		kinds = append(kinds, "dscp")
	}
	if m.Direction != "" || m.Link != "" {
		kinds = append(kinds, "context")
	}
	sort.Strings(kinds)
	switch len(kinds) {
	case 0:
		return "any"
	case 1:
		return kinds[0]
	default:
		return "mixed"
	}
}

// Activate 产生新 generation 并标记 pending。generation 单调递增，回滚也不复用。
func (s *SQLite) Activate(ctx context.Context, id string, rev int64, actor string) (Generation, error) {
	now := time.Now()
	var gen Generation
	err := s.withImmediateTx(ctx, func(tx dbtx) error {
		if rev <= 0 {
			err := tx.QueryRowContext(ctx,
				`SELECT latest_revision FROM policies WHERE id = ? AND deleted_at_ms IS NULL`,
				id).Scan(&rev)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: policy %q", ErrNotFound, id)
			}
			if err != nil {
				return fmt.Errorf("read latest revision: %w", err)
			}
			if rev <= 0 {
				return fmt.Errorf("%w: policy %q has no revisions", ErrNotFound, id)
			}
		}
		var hash string
		err := tx.QueryRowContext(ctx,
			`SELECT v.document_hash FROM policies p
			 JOIN policy_versions v ON v.policy_id = p.id
			 WHERE p.id = ? AND v.revision = ? AND p.deleted_at_ms IS NULL`,
			id, rev).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: policy %q revision %d", ErrNotFound, id, rev)
		}
		if err != nil {
			return fmt.Errorf("read policy revision: %w", err)
		}
		var current uint64
		if err := tx.QueryRowContext(ctx,
			`SELECT generation FROM active_state WHERE singleton = 1`).Scan(&current); err != nil {
			return fmt.Errorf("read generation: %w", err)
		}
		gen = Generation(current + 1)
		if _, err := tx.ExecContext(ctx, `UPDATE active_state SET
			generation = ?, policy_id = ?, revision = ?, desired_hash = ?,
			status = ?, last_error = '', updated_at_ms = ?
			WHERE singleton = 1`,
			uint64(gen), id, rev, hash, StatusPending, now.UnixMilli()); err != nil {
			return fmt.Errorf("update active state: %w", err)
		}
		return appendAuditTx(ctx, tx, AuditEntry{
			At:         now,
			Actor:      actor,
			Action:     "policy.activate",
			ObjectType: "policy",
			ObjectID:   id,
			Revision:   rev,
			Generation: uint64(gen),
			Result:     "ok",
			DetailJSON: detailJSON(map[string]string{"hash": hash}),
		})
	})
	if err != nil {
		return 0, fmt.Errorf("store: activate: %w", err)
	}
	return gen, nil
}

func detailJSON(kv map[string]string) string {
	data, err := json.Marshal(kv)
	if err != nil {
		return "{}"
	}
	return string(data)
}

// MarkApplied 只更新 applied_* 与 status，并写 policy.applied 审计。
func (s *SQLite) MarkApplied(ctx context.Context, gen uint64, hash string, status Status, errMsg string) error {
	if status != StatusApplied && status != StatusPendingRestart && status != StatusFailed {
		return fmt.Errorf("store: mark applied: invalid status %q", status)
	}
	now := time.Now()
	err := s.withImmediateTx(ctx, func(tx dbtx) error {
		res, err := tx.ExecContext(ctx, `UPDATE active_state SET
			applied_hash = ?, applied_generation = ?, status = ?, last_error = ?,
			updated_at_ms = ?
			WHERE singleton = 1 AND generation = ?`,
			hash, gen, status, errMsg, now.UnixMilli(), gen)
		if err != nil {
			return fmt.Errorf("update applied state: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: generation %d", ErrStaleGeneration, gen)
		}
		return appendAuditTx(ctx, tx, AuditEntry{
			At:         now,
			Actor:      "system",
			Action:     "policy.applied",
			ObjectType: "generation",
			ObjectID:   fmt.Sprint(gen),
			Generation: gen,
			Result:     string(status),
			DetailJSON: detailJSON(map[string]string{"hash": hash, "error": errMsg}),
		})
	})
	if err != nil {
		return fmt.Errorf("store: mark applied: %w", err)
	}
	return nil
}

// MarkDegraded 记录降级状态；generation 必须仍然存在。
func (s *SQLite) MarkDegraded(ctx context.Context, gen uint64, errMsg string) error {
	now := time.Now()
	err := s.withImmediateTx(ctx, func(tx dbtx) error {
		res, err := tx.ExecContext(ctx, `UPDATE active_state SET
			status = ?, last_error = ?, updated_at_ms = ?
			WHERE singleton = 1 AND generation = ?`,
			StatusDegraded, errMsg, now.UnixMilli(), gen)
		if err != nil {
			return fmt.Errorf("update degraded state: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: generation %d", ErrStaleGeneration, gen)
		}
		return appendAuditTx(ctx, tx, AuditEntry{
			At:         now,
			Actor:      "system",
			Action:     "policy.degraded",
			ObjectType: "generation",
			ObjectID:   fmt.Sprint(gen),
			Generation: gen,
			Result:     string(StatusDegraded),
			DetailJSON: detailJSON(map[string]string{"error": errMsg}),
		})
	})
	if err != nil {
		return fmt.Errorf("store: mark degraded: %w", err)
	}
	return nil
}

// MarkFailed 记录不可自动恢复的失败；generation 必须仍然存在。
func (s *SQLite) MarkFailed(ctx context.Context, gen uint64, errMsg string) error {
	now := time.Now()
	err := s.withImmediateTx(ctx, func(tx dbtx) error {
		res, err := tx.ExecContext(ctx, `UPDATE active_state SET
			status = ?, last_error = ?, updated_at_ms = ?
			WHERE singleton = 1 AND generation = ?`,
			StatusFailed, errMsg, now.UnixMilli(), gen)
		if err != nil {
			return fmt.Errorf("update failed state: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: generation %d", ErrStaleGeneration, gen)
		}
		return appendAuditTx(ctx, tx, AuditEntry{
			At:         now,
			Actor:      "system",
			Action:     "policy.failed",
			ObjectType: "generation",
			ObjectID:   fmt.Sprint(gen),
			Generation: gen,
			Result:     string(StatusFailed),
			DetailJSON: detailJSON(map[string]string{"error": errMsg}),
		})
	})
	if err != nil {
		return fmt.Errorf("store: mark failed: %w", err)
	}
	return nil
}
