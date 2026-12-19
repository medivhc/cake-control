package dataplane

import (
	"context"
	"errors"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

// DataPlane 是控制面唯一能看到的数据面接口。
// 见 docs/DESIGN.md §6.1。
type DataPlane interface {
	Name() string
	Capabilities(ctx context.Context) (apiv1.Capabilities, error)
	Apply(ctx context.Context, req ApplyRequest) (ApplyResult, error)
	Snapshot(ctx context.Context) (Snapshot, error)
	// Subscribe 可选；不支持时返回 ErrUnsupported，调用方退回轮询。
	Subscribe(ctx context.Context) (<-chan Event, error)
	Close() error
}

// ApplyRequest 是一次幂等的整份配置应用请求。
type ApplyRequest struct {
	Generation         uint64 `json:"generation"`
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
	IdempotencyKey     string `json:"idempotency_key"`
	DryRun             bool   `json:"dry_run,omitempty"`
	Config             Config `json:"config"`
}

// ApplyResult 是 Apply 的结果。
type ApplyResult struct {
	Accepted          bool               `json:"accepted"`
	AppliedGeneration uint64             `json:"applied_generation"`
	RequiresRestart   bool               `json:"requires_restart,omitempty"`
	Warnings          []string           `json:"warnings,omitempty"`
	Diagnostics       []apiv1.Diagnostic `json:"diagnostics,omitempty"`
}

// Config 是单条链路的期望配置。
type Config struct {
	Link      string          `json:"link"`
	Direction string          `json:"direction"`
	Tuncake   *TuncakeConfig  `json:"tuncake,omitempty"`
	Fwdstack  *FwdstackConfig `json:"fwdstack,omitempty"`
}

// TuncakeConfig 只承载控制面拥有的字段；速率 bit/s，时长 ns。
// 未知/未设置字段由数据面保持原值。
type TuncakeConfig struct {
	RateBits        uint64 `json:"rate_bits"`
	TargetNS        int64  `json:"target_ns"`
	IntervalNS      int64  `json:"interval_ns"`
	TinMode         string `json:"tin_mode,omitempty"`
	FlowMode        string `json:"flow_mode,omitempty"`
	ECN             *bool  `json:"ecn,omitempty"`
	Wash            *bool  `json:"wash,omitempty"`
	Overhead        *int   `json:"overhead,omitempty"`
	MPU             *int   `json:"mpu,omitempty"`
	ACKFilter       string `json:"ack_filter,omitempty"`
	Limit           *int   `json:"limit,omitempty"`
	AutorateIngress *bool  `json:"autorate_ingress,omitempty"`
}

// FwdstackConfig 是“合并到现有 YAML”的部分配置，不是完整替换。
type FwdstackConfig struct {
	QueueKind  string            `json:"queue_kind,omitempty"`
	QueueLimit int               `json:"queue_limit,omitempty"`
	Raw        map[string]string `json:"raw,omitempty"`
}

// Health 是数据面健康状态。
type Health string

const (
	HealthHealthy     Health = "healthy"
	HealthDegraded    Health = "degraded"
	HealthUnavailable Health = "unavailable"
)

// Snapshot 是数据面运行时快照。
type Snapshot struct {
	Name       string               `json:"name"`
	Generation uint64               `json:"generation"`
	At         time.Time            `json:"at"`
	Health     Health               `json:"health"`
	Links      map[string]LinkStats `json:"links"`
	Tins       []TinStats           `json:"tins,omitempty"`
	Flows      []FlowStats          `json:"flows,omitempty"`
	Capacity   *CapacitySample      `json:"capacity,omitempty"`
}

// LinkStats 是链路级累计计数。
type LinkStats struct {
	Name         string `json:"name"`
	Up           bool   `json:"up"`
	RateBps      uint64 `json:"rate_bps"`
	Bytes        uint64 `json:"bytes"`
	Packets      uint64 `json:"packets"`
	Drops        uint64 `json:"drops"`
	ECNMarks     uint64 `json:"ecn_marks"`
	BacklogBytes uint64 `json:"backlog_bytes"`
	// W-12：CAKE sojourn 代理（enqueue→dequeue，非端到端 RTT），单位 ns。
	// 旧数据面缺失时为零，控制面按无 RTT 样本处理并进入 fallback。
	BaseDelayNS int64 `json:"base_delay_ns,omitempty"`
	PeakDelayNS int64 `json:"peak_delay_ns,omitempty"`
	AvgDelayNS  int64 `json:"avg_delay_ns,omitempty"`
}

// TinStats 是 per-tin 累计计数。
type TinStats struct {
	Tin      int    `json:"tin"`
	Bytes    uint64 `json:"bytes"`
	Packets  uint64 `json:"packets"`
	Drops    uint64 `json:"drops"`
	ECNMarks uint64 `json:"ecn_marks"`
}

// FlowStats 是单流统计（可选能力 flow-stats）。
type FlowStats struct {
	Link    string `json:"link"`
	Proto   uint8  `json:"proto"`
	Src     string `json:"src"`
	Dst     string `json:"dst"`
	SPort   uint16 `json:"sport"`
	DPort   uint16 `json:"dport"`
	FwMark  uint32 `json:"fwmark"`
	Bytes   uint64 `json:"bytes"`
	Packets uint64 `json:"packets"`
}

// CapacitySample 是 tun-cake CAKE ingress 测量的 250ms 样本。
// 见 docs/DESIGN.md §7.2。
type CapacitySample struct {
	Seq                 uint64    `json:"seq"`
	At                  time.Time `json:"at"`
	WindowBytes         uint64    `json:"window_bytes"`
	WindowDurationNS    int64     `json:"window_duration_ns"`
	PacketIntervalNS    int64     `json:"packet_interval_ns"`
	AvgPacketIntervalNS int64     `json:"avg_packet_interval_ns"`
	EstimatedPeakBps    uint64    `json:"estimated_peak_bps"`
	WindowsClosed       uint64    `json:"windows_closed"`
	LastWindowAt        time.Time `json:"last_window_at"`
}

// Event 是可选 subscribe 流中的事件。
type Event struct {
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	At         time.Time `json:"at"`
	Generation uint64    `json:"generation,omitempty"`
	Message    string    `json:"message,omitempty"`
}

// 稳定的数据面错误分类；调用方用 errors.Is 判断。
var (
	ErrUnavailable     = errors.New("dataplane: unavailable")
	ErrUnsupported     = errors.New("dataplane: unsupported")
	ErrConflict        = errors.New("dataplane: generation conflict")
	ErrRejected        = errors.New("dataplane: rejected")
	ErrRequiresRestart = errors.New("dataplane: requires restart")
)
