package store

import (
	"context"

	"github.com/medivhc/cake-control/internal/policy"
)

// 本文件预留给 W-10 的写事务：SaveRevision/Activate/MarkApplied/MarkDegraded。
// SaveRevision 在单事务内写 revision 与派生规则索引。
// TODO(W-10)。
func (s *SQLite) SaveRevision(ctx context.Context, doc policy.Document, actor string) (Revision, error) {
	_, _ = ctx, doc
	_ = actor
	return Revision{}, ErrNotImplemented
}

// Activate 产生新 generation 并标记 pending。
// TODO(W-10)。
func (s *SQLite) Activate(ctx context.Context, id string, rev int64, actor string) (Generation, error) {
	_, _, _ = ctx, id, rev
	_ = actor
	return 0, ErrNotImplemented
}

// MarkApplied 记录已应用到数据面的代际。
// TODO(W-10)。
func (s *SQLite) MarkApplied(ctx context.Context, gen uint64, hash string, status Status, errMsg string) error {
	_, _, _, _ = ctx, gen, hash, status
	_ = errMsg
	return ErrNotImplemented
}

// MarkDegraded 记录降级状态。
// TODO(W-10)。
func (s *SQLite) MarkDegraded(ctx context.Context, gen uint64, errMsg string) error {
	_, _ = ctx, gen
	_ = errMsg
	return ErrNotImplemented
}
