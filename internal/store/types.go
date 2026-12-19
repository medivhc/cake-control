package store

import "time"

// Status 是 active_state 的状态机。
type Status string

const (
	StatusPending          Status = "pending"
	StatusApplied          Status = "applied"
	StatusDegraded         Status = "degraded"
	StatusFailed           Status = "failed"
	StatusPendingRestart   Status = "pending_restart"
	StatusDegradedReadonly Status = "degraded_readonly"
)

// ActiveState 是当前 desired/applied 状态。
type ActiveState struct {
	Generation        uint64
	PolicyID          string
	Revision          int64
	DesiredHash       string
	AppliedHash       string
	AppliedGeneration uint64
	Status            Status
	LastError         string
	UpdatedAt         time.Time
}

// PolicySummary 是策略列表项。
type PolicySummary struct {
	ID             string
	Name           string
	Priority       int
	Enabled        bool
	LatestRevision int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// PolicyRecord 是策略元数据。
type PolicyRecord struct {
	PolicySummary
	Description string
}

// Revision 是一次写入后的 revision。
type Revision struct {
	PolicyID  string
	Revision  int64
	Hash      string
	CreatedAt time.Time
}

// RevisionSummary 是历史 revision 列表项。
type RevisionSummary struct {
	Revision  int64
	Hash      string
	CreatedBy string
	CreatedAt time.Time
}

// Generation 是一次激活产生的新代际。
type Generation uint64

// AuditFilter 是审计查询条件。
type AuditFilter struct {
	Actor      string
	Action     string
	ObjectType string
	ObjectID   string
	Since      time.Time
	Until      time.Time
	Limit      int
}

// AuditEntry 是一条审计记录。
type AuditEntry struct {
	ID         int64
	At         time.Time
	Actor      string
	Action     string
	ObjectType string
	ObjectID   string
	Revision   int64
	Generation uint64
	RequestID  string
	Result     string
	DetailJSON string
	PrevHash   string
	Hash       string
}

// AutorateState 是持久化的 autorate 状态。
type AutorateState struct {
	LinkID      string
	Tin         int
	Mode        string
	State       string
	RateBps     uint64
	MinBps      uint64
	MaxBps      uint64
	PeakBps     uint64
	BaseDelayNS int64
	PeakDelayNS int64
	TargetNS    int64
	IntervalNS  int64
	LastChange  time.Time
	UpdatedAt   time.Time
}

// Sample 是 autorate 采样记录。
type Sample struct {
	LinkID       string
	At           time.Time
	RateBps      uint64
	PeakBps      uint64
	BaseDelayNS  int64
	PeakDelayNS  int64
	Drops        uint64
	ECNMarks     uint64
	BacklogBytes uint64
	State        string
}

// Event 是系统事件。
type Event struct {
	ID         int64
	At         time.Time
	Severity   string
	Code       string
	Message    string
	LinkID     string
	DetailJSON string
}
