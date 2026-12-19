package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/policy"
)

// LastGood 是成功 apply 后原子写入的 fail-static 快照（DESIGN §3）。
// 它不是第二真源，仅用于 DB 损坏/不可打开时的只读降级展示与启动。
type LastGood struct {
	Generation uint64                      `json:"generation"`
	Hash       string                      `json:"hash"`
	PolicyID   string                      `json:"policy_id"`
	Revision   int64                       `json:"revision"`
	CompiledAt time.Time                   `json:"compiled_at"`
	Configs    map[string]dataplane.Config `json:"configs"`
}

// LastGoodPath 返回与数据库同目录的 last_good.json 路径。
func LastGoodPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "last_good.json")
}

// WriteLastGood 通过临时文件 + fsync + rename 原子写入 fail-static 快照，
// 并对父目录 fsync 保证 crash 后目录项可见。
func WriteLastGood(dbPath string, lg LastGood) error {
	if strings.TrimSpace(dbPath) == "" {
		return errors.New("store: db path is required for last_good")
	}
	if err := lg.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(lg, "", "  ")
	if err != nil {
		return fmt.Errorf("store: encode last_good: %w", err)
	}
	data = append(data, '\n')
	dst := LastGoodPath(dbPath)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create last_good dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "last_good.json.tmp-*")
	if err != nil {
		return fmt.Errorf("store: create last_good temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("store: chmod last_good temp: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("store: write last_good temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("store: sync last_good temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("store: close last_good temp: %w", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("store: rename last_good: %w", err)
	}
	if err := fsyncDir(dir); err != nil {
		return fmt.Errorf("store: sync last_good dir: %w", err)
	}
	return nil
}

// ReadLastGood 读取并校验 last_good.json。
func ReadLastGood(dbPath string) (LastGood, error) {
	var lg LastGood
	path := LastGoodPath(dbPath)
	data, err := os.ReadFile(path)
	if err != nil {
		return lg, fmt.Errorf("store: read last_good: %w", err)
	}
	if err := json.Unmarshal(data, &lg); err != nil {
		return lg, fmt.Errorf("store: decode last_good: %w", err)
	}
	if err := lg.Validate(); err != nil {
		return lg, fmt.Errorf("store: invalid last_good: %w", err)
	}
	return lg, nil
}

// Validate 检查快照的基本完整性。
func (lg LastGood) Validate() error {
	if lg.Generation == 0 {
		return errors.New("last_good: generation must be > 0")
	}
	if strings.TrimSpace(lg.Hash) == "" {
		return errors.New("last_good: hash is required")
	}
	if strings.TrimSpace(lg.PolicyID) == "" {
		return errors.New("last_good: policy_id is required")
	}
	if lg.Revision <= 0 {
		return errors.New("last_good: revision must be > 0")
	}
	if lg.CompiledAt.IsZero() {
		return errors.New("last_good: compiled_at is required")
	}
	if lg.Configs == nil {
		return errors.New("last_good: configs is required")
	}
	return nil
}

// LastGoodStore 是 DB 不可用时的只读降级 Store。所有写操作返回 ErrReadOnly；
// 读接口只暴露 last_good 快照中的状态，不伪造策略正文、审计或事件。
type LastGoodStore struct {
	lg       LastGood
	dbErrMsg string
}

// NewLastGoodStore 用 last_good 快照构造只读降级 Store。
func NewLastGoodStore(lg LastGood, dbErrMsg string) *LastGoodStore {
	return &LastGoodStore{lg: lg, dbErrMsg: dbErrMsg}
}

func (s *LastGoodStore) Migrate(context.Context) error { return ErrReadOnly }
func (s *LastGoodStore) Close() error                  { return nil }

func (s *LastGoodStore) Active(context.Context) (ActiveState, error) {
	msg := s.dbErrMsg
	if msg == "" {
		msg = "database unavailable; degraded read-only last_good"
	}
	return ActiveState{
		Generation:        s.lg.Generation,
		PolicyID:          s.lg.PolicyID,
		Revision:          s.lg.Revision,
		DesiredHash:       s.lg.Hash,
		AppliedHash:       s.lg.Hash,
		AppliedGeneration: s.lg.Generation,
		Status:            StatusDegradedReadonly,
		LastError:         msg,
		UpdatedAt:         s.lg.CompiledAt,
	}, nil
}

func (s *LastGoodStore) ListPolicies(context.Context, bool) ([]PolicySummary, error) {
	return []PolicySummary{{
		ID:             s.lg.PolicyID,
		Name:           s.lg.PolicyID,
		Priority:       0,
		Enabled:        true,
		LatestRevision: s.lg.Revision,
		CreatedAt:      s.lg.CompiledAt,
		UpdatedAt:      s.lg.CompiledAt,
	}}, nil
}

func (s *LastGoodStore) GetPolicy(context.Context, string) (PolicyRecord, error) {
	// 降级模式只有快照摘要，不伪造策略元数据；调用方应查看 /v1/state。
	return PolicyRecord{}, ErrNotFound
}

func (s *LastGoodStore) GetRevision(context.Context, string, int64) (policy.Document, error) {
	return policy.Document{}, ErrReadOnly
}

func (s *LastGoodStore) ListRevisions(context.Context, string) ([]RevisionSummary, error) {
	return []RevisionSummary{}, nil
}

func (s *LastGoodStore) Audit(context.Context, AuditFilter) ([]AuditEntry, error) {
	return []AuditEntry{}, nil
}

func (s *LastGoodStore) ListEvents(context.Context, int) ([]Event, error) {
	return []Event{}, nil
}

func (s *LastGoodStore) ListAutorate(context.Context) ([]AutorateState, error) {
	return []AutorateState{}, nil
}

func (s *LastGoodStore) SaveRevision(context.Context, policy.Document, string) (Revision, error) {
	return Revision{}, ErrReadOnly
}
func (s *LastGoodStore) Activate(context.Context, string, int64, string) (Generation, error) {
	return 0, ErrReadOnly
}
func (s *LastGoodStore) MarkApplied(context.Context, uint64, string, Status, string) error {
	return ErrReadOnly
}
func (s *LastGoodStore) MarkDegraded(context.Context, uint64, string) error { return ErrReadOnly }
func (s *LastGoodStore) MarkFailed(context.Context, uint64, string) error   { return ErrReadOnly }
func (s *LastGoodStore) SaveAutorate(context.Context, AutorateState) error  { return ErrReadOnly }
func (s *LastGoodStore) AppendSample(context.Context, Sample) error         { return ErrReadOnly }
func (s *LastGoodStore) AppendAudit(context.Context, AuditEntry) error      { return ErrReadOnly }
func (s *LastGoodStore) AppendEvent(context.Context, Event) error           { return ErrReadOnly }
func (s *LastGoodStore) Backup(context.Context, string) error               { return ErrReadOnly }

// LastGoodGeneration 返回快照的代际，便于测试/诊断。
func (s *LastGoodStore) LastGoodGeneration() uint64 { return s.lg.Generation }
