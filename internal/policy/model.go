package policy

import (
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

// APIVersion 与 api/v1 保持同一字符串。
const APIVersion = apiv1.APIVersion

// 对外 wire 类型别名：语义以 api/v1 为准，本包只增加编译期字段。
// 见 docs/DESIGN.md §4.1。
type (
	Document     = apiv1.Document
	LinkPolicy   = apiv1.LinkPolicy
	RatePolicy   = apiv1.RatePolicy
	ShaperPolicy = apiv1.ShaperPolicy
	Rule         = apiv1.Rule
	Match        = apiv1.Match
	PortRange    = apiv1.PortRange
	Action       = apiv1.Action
	Defaults     = apiv1.Defaults
	AutorateDoc  = apiv1.AutorateDoc
	Diagnostic   = apiv1.Diagnostic
	Direction    = apiv1.Direction
	Capabilities = apiv1.Capabilities
)

// 方向常量转发，便于策略代码少一层 import。
const (
	DirIngress = apiv1.DirIngress
	DirEgress  = apiv1.DirEgress
)

// Class 是用户可见的逻辑流量类别。
type Class string

const (
	ClassBulk       Class = "bulk"
	ClassBestEffort Class = "best_effort"
	ClassVideo      Class = "video"
	ClassVoice      Class = "voice"
)

// DefaultValues 是 W-01 设计确定的保守默认值。
// 见 docs/DESIGN.md §0.12、§7.5；修改必须同步设计与单测。
type DefaultValues struct {
	MinBps       uint64
	MaxBps       uint64
	InitialBps   uint64
	Autorate     string
	TargetMS     int
	IntervalMS   int
	RespectPeak  bool
	Tick         time.Duration
	ProbeWindows int
	HoldWindows  int
	Class        Class
}

// Default 返回 MVP 默认值：autorate 关闭、class=best_effort、
// 1 Mbit/s..1 Gbit/s、CoDel target 5ms / interval 100ms。
func Default() DefaultValues {
	return DefaultValues{
		MinBps:       1_000_000,
		MaxBps:       1_000_000_000,
		InitialBps:   0,
		Autorate:     "off",
		TargetMS:     5,
		IntervalMS:   100,
		RespectPeak:  true,
		Tick:         250 * time.Millisecond,
		ProbeWindows: 4,
		HoldWindows:  2,
		Class:        ClassBestEffort,
	}
}
