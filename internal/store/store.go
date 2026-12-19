package store

import (
	"context"
	"errors"

	"github.com/medivhc/cake-control/internal/policy"
)

// ErrNotImplemented 表示该 Store 方法尚未实现（W-10）。
var ErrNotImplemented = errors.New("store: not implemented")

// ErrNotFound 表示策略、revision 或 active_state 不存在。
var ErrNotFound = errors.New("store: not found")

// ErrStaleGeneration 表示要标记的代际已被更新或从未存在。
var ErrStaleGeneration = errors.New("store: stale generation")

// ErrReadOnly 表示控制面处于 last_good 降级只读模式，拒绝一切写操作。
var ErrReadOnly = errors.New("store: degraded read-only")

// Store 是 W-01 定义的最小持久化接口。见 docs/DESIGN.md §5.3。
type Store interface {
	Migrate(ctx context.Context) error
	Close() error

	Active(ctx context.Context) (ActiveState, error)
	ListPolicies(ctx context.Context, includeDeleted bool) ([]PolicySummary, error)
	GetPolicy(ctx context.Context, id string) (PolicyRecord, error)
	GetRevision(ctx context.Context, id string, rev int64) (policy.Document, error)
	ListRevisions(ctx context.Context, id string) ([]RevisionSummary, error)
	Audit(ctx context.Context, filter AuditFilter) ([]AuditEntry, error)
	ListEvents(ctx context.Context, limit int) ([]Event, error)
	ListAutorate(ctx context.Context) ([]AutorateState, error)

	SaveRevision(ctx context.Context, doc policy.Document, actor string) (Revision, error)
	Activate(ctx context.Context, id string, rev int64, actor string) (Generation, error)
	MarkApplied(ctx context.Context, gen uint64, hash string, status Status, errMsg string) error
	MarkDegraded(ctx context.Context, gen uint64, errMsg string) error
	MarkFailed(ctx context.Context, gen uint64, errMsg string) error

	SaveAutorate(ctx context.Context, st AutorateState) error
	AppendSample(ctx context.Context, s Sample) error
	AppendAudit(ctx context.Context, e AuditEntry) error
	AppendEvent(ctx context.Context, e Event) error

	Backup(ctx context.Context, dst string) error
}
