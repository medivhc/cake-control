package policy

import (
	"time"

	"github.com/medivhc/cake-control/internal/rules"
)

// Compiled 是校验通过、可直接下发的不可变编译结果。
// 见 docs/DESIGN.md §4.5。
//
// 依赖说明：W-01 同时要求 rules→policy 与 Compiled.Program→rules，
// 会形成 import 环；W-02 取 rules 只依赖 api/v1、policy→rules 的边，
// 对外签名不变，已在 docs/ENGINEERING.md 记录。
type Compiled struct {
	Generation uint64
	Hash       [32]byte
	PolicyID   string
	Revision   int64
	Links      map[string]CompiledLink
	Program    *rules.Program
	Autorate   map[string]AutorateConfig
	CreatedAt  time.Time
}

// CompiledLink 是单条链路的编译结果。
type CompiledLink struct {
	Link      string
	Direction Direction
	Rate      RatePolicy
	Shaper    ShaperPolicy
	Tuncake   TuncakeConfig
	Fwdstack  FwdstackConfig
}

// TuncakeConfig 只承载控制面拥有、需要下发的 tun-cake 字段。
// 速率 bit/s，时长 ns；与 dataplane.TuncakeConfig 的映射在适配器完成。
type TuncakeConfig struct {
	RateBits        uint64
	TargetNS        int64
	IntervalNS      int64
	TinMode         string
	FlowMode        string
	ECN             *bool
	Wash            *bool
	Overhead        *int
	MPU             *int
	ACKFilter       string
	Limit           *int
	AutorateIngress *bool
}

// FwdstackConfig 是“合并到现有 YAML”的部分配置。
type FwdstackConfig struct {
	QueueKind  string
	QueueLimit int
	Raw        map[string]string
}

// AutorateConfig 是单链路的控制器配置。
type AutorateConfig struct {
	Mode        string
	MinBps      uint64
	MaxBps      uint64
	InitialBps  uint64
	Target      time.Duration
	Interval    time.Duration
	RespectPeak bool
}

// Compile 把 Document 编译为 Compiled，并返回全量诊断。
//
// TODO(W-10): 实现纯函数编译、RFC 8785 canonical JSON、class→fwmark
// 逆映射、规则排序/去重、诊断与 Hash。当前只返回未实现错误。
func Compile(doc Document, caps Capabilities) (Compiled, []Diagnostic) {
	_ = doc
	_ = caps
	return Compiled{}, []Diagnostic{{
		Severity: "error",
		Code:     "policy.not_implemented",
		Path:     "/",
		Message:  "W-10: policy.Compile 尚未实现",
	}}
}
