package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Entry 是一条审计记录。
type Entry struct {
	At         time.Time
	Actor      string
	Action     string
	ObjectType string
	ObjectID   string
	Revision   int64
	Generation uint64
	RequestID  string
	Result     string
	Detail     map[string]string
	PrevHash   string
	Hash       string
}

// Chain 是可选哈希链；Append 计算并填入 Hash。
// TODO(W-10): 与 store 的 prev_hash 事务绑定，并支持校验/导出。
type Chain struct{ last string }

// NewChain 从上一哈希创建链。
func NewChain(prev string) *Chain { return &Chain{last: prev} }

// Append 计算 Hash 并返回新条目。
func (c *Chain) Append(e Entry) Entry {
	e.PrevHash = c.last
	payload, _ := json.Marshal(struct {
		At         int64             `json:"at"`
		Actor      string            `json:"actor"`
		Action     string            `json:"action"`
		ObjectType string            `json:"object_type"`
		ObjectID   string            `json:"object_id"`
		Revision   int64             `json:"revision"`
		Generation uint64            `json:"generation"`
		RequestID  string            `json:"request_id"`
		Result     string            `json:"result"`
		Detail     map[string]string `json:"detail"`
		PrevHash   string            `json:"prev_hash"`
	}{e.At.UnixMilli(), e.Actor, e.Action, e.ObjectType, e.ObjectID,
		e.Revision, e.Generation, e.RequestID, e.Result, e.Detail, e.PrevHash})
	sum := sha256.Sum256(payload)
	e.Hash = "sha256:" + hex.EncodeToString(sum[:])
	c.last = e.Hash
	return e
}

// Last 返回链尾哈希。
func (c *Chain) Last() string { return c.last }

// VerifyChain 校验一组按时间升序排列的审计条目是否从 prev 开始正确链接。
// 任一条目的 prev_hash 或 hash 不匹配时返回错误，用于导出/备份自检。
func VerifyChain(prev string, entries []Entry) error {
	chain := NewChain(prev)
	for i, e := range entries {
		if e.PrevHash != chain.Last() {
			return fmt.Errorf("audit: entry %d prev_hash = %q, want %q", i, e.PrevHash, chain.Last())
		}
		got := chain.Append(e)
		if got.Hash != e.Hash {
			return fmt.Errorf("audit: entry %d hash = %q, want %q", i, e.Hash, got.Hash)
		}
	}
	return nil
}
