package tuncake

import (
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

// AdminProto 是 tun-cake admin JSON-line 协议的当前版本。
// 与 dataplane.ProtoVersion 保持一致；不兼容变更升到 2。
const AdminProto = public.ProtoVersion

// 冻结的 admin op 名称。
const (
	OpHello     = "hello"
	OpDescribe  = "describe"
	OpApply     = "apply"
	OpSnapshot  = "snapshot"
	OpSubscribe = "subscribe"
	OpPing      = "ping"
)

// adminRequest 是单行 JSON 请求，字段与 docs/DESIGN.md §6.2 对齐。
// 新增字段必须可被旧数据面忽略。
type adminRequest struct {
	ID                 string              `json:"id,omitempty"`
	Proto              int                 `json:"proto"`
	Op                 string              `json:"op"`
	Generation         uint64              `json:"generation,omitempty"`
	ExpectedGeneration uint64              `json:"expected_generation,omitempty"`
	IdempotencyKey     string              `json:"idempotency_key,omitempty"`
	DryRun             bool                `json:"dry_run,omitempty"`
	Config             *public.Config      `json:"config,omitempty"`
	Since              *time.Time          `json:"since,omitempty"`
	Capabilities       *apiv1.Capabilities `json:"capabilities,omitempty"`
}

// adminResponse 是单行 JSON 响应。错误与成功互斥。
type adminResponse struct {
	ID                string              `json:"id,omitempty"`
	OK                bool                `json:"ok"`
	Proto             int                 `json:"proto"`
	AppliedGeneration uint64              `json:"applied_generation,omitempty"`
	RequiresRestart   bool                `json:"requires_restart,omitempty"`
	Warnings          []string            `json:"warnings,omitempty"`
	Diagnostics       []apiv1.Diagnostic  `json:"diagnostics,omitempty"`
	Error             *adminError         `json:"error,omitempty"`
	Capabilities      *apiv1.Capabilities `json:"capabilities,omitempty"`
	Snapshot          *public.Snapshot    `json:"snapshot,omitempty"`
	// describe 的兼容字段：旧数据面可能只回 applied_generation。
	Generation uint64   `json:"generation,omitempty"`
	Features   []string `json:"features,omitempty"`
	Tins       int      `json:"tins,omitempty"`
	TinOrder   []uint8  `json:"tin_order,omitempty"`
	Version    string   `json:"version,omitempty"`
}

type adminError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}
