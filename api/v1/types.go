package apiv1

// APIVersion 是当前对外 wire 版本；不兼容变更必须升到 /v2。
// 见 docs/DESIGN.md §10.1。
const APIVersion = "cake-control/v1"

// Direction 表示链路方向。
type Direction string

const (
	// DirIngress 是入向整形（接收方向）。
	DirIngress Direction = "ingress"
	// DirEgress 是出向整形（发送方向）。
	DirEgress Direction = "egress"
)

// Document 是一份不可变的策略 revision。见 docs/DESIGN.md §4.1。
type Document struct {
	APIVersion string       `json:"apiVersion"`
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Priority   int          `json:"priority"`
	Links      []LinkPolicy `json:"links"`
	Rules      []Rule       `json:"rules"`
	Autorate   *AutorateDoc `json:"autorate,omitempty"`
	Defaults   Defaults     `json:"defaults,omitempty"`
}

// LinkPolicy 描述一条逻辑链路的整形与队列参数。
type LinkPolicy struct {
	Link      string       `json:"link"`
	Direction Direction    `json:"direction"`
	Rate      RatePolicy   `json:"rate"`
	Shaper    ShaperPolicy `json:"shaper"`
}

// RatePolicy 是整形速率与 CoDel 参数；速率单位统一为 bit/s。
type RatePolicy struct {
	MinBps     uint64 `json:"min_bps"`
	MaxBps     uint64 `json:"max_bps"`
	InitialBps uint64 `json:"initial_bps"`
	Autorate   string `json:"autorate"` // off | cake-ingress | codel | hybrid
	TargetMS   int    `json:"target_ms,omitempty"`
	IntervalMS int    `json:"interval_ms,omitempty"`
	PeakHold   bool   `json:"respect_peak,omitempty"`
}

// ShaperPolicy 是构造期/运行期队列参数。
type ShaperPolicy struct {
	TinMode   string `json:"tin_mode"`
	FlowMode  string `json:"flow_mode"`
	ECN       bool   `json:"ecn"`
	Wash      bool   `json:"wash"`
	Overhead  int    `json:"overhead"`
	MPU       int    `json:"mpu"`
	ACKFilter string `json:"ack_filter"`
	Limit     int    `json:"limit,omitempty"`
}

// Rule 是一条分流规则；Priority 越大越先匹配。
type Rule struct {
	ID       string `json:"id"`
	Priority int    `json:"priority"`
	// Enabled 省略/nil 归一化为 true；显式 false 才禁用。
	Enabled *bool  `json:"enabled,omitempty"`
	Match   Match  `json:"match"`
	Action  Action `json:"action"`
}

// Match 是分流匹配条件；同一维度内 OR，不同维度之间 AND。
type Match struct {
	Apps      []string    `json:"apps,omitempty"`
	Domains   []string    `json:"domains,omitempty"`
	CIDRs     []string    `json:"cidrs,omitempty"`
	Ports     []PortRange `json:"ports,omitempty"`
	Protocols []string    `json:"protocols,omitempty"`
	DSCP      []uint8     `json:"dscp,omitempty"`
	Direction Direction   `json:"direction,omitempty"`
	Link      string      `json:"link,omitempty"`
}

// PortRange 是端口区间；Proto 为 tcp|udp|any。
type PortRange struct {
	Proto string `json:"proto"`
	From  uint16 `json:"from"`
	To    uint16 `json:"to"`
}

// Action 描述命中规则后的处理；Class 与 Tin 互斥，Tin 优先。
type Action struct {
	Class   string  `json:"class,omitempty"`
	Tin     *int    `json:"tin,omitempty"`
	RateBps *uint64 `json:"rate_bps,omitempty"`
	Mark    *uint32 `json:"mark,omitempty"`
	Drop    bool    `json:"drop,omitempty"`
}

// AutorateDoc 是策略级的 autorate 覆盖值。
type AutorateDoc struct {
	Mode        string `json:"mode,omitempty"`
	MinBps      uint64 `json:"min_bps,omitempty"`
	MaxBps      uint64 `json:"max_bps,omitempty"`
	InitialBps  uint64 `json:"initial_bps,omitempty"`
	TargetMS    int    `json:"target_ms,omitempty"`
	IntervalMS  int    `json:"interval_ms,omitempty"`
	RespectPeak *bool  `json:"respect_peak,omitempty"`
}

// Defaults 是策略默认动作。
type Defaults struct {
	Class string `json:"class,omitempty"`
}

// Diagnostic 是一条可定位的校验/编译诊断。
type Diagnostic struct {
	Severity string `json:"severity"` // error|warning
	Code     string `json:"code"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

// Problem 是 RFC 7807 application/problem+json 的响应体。
// 见 docs/DESIGN.md §10.1。
type Problem struct {
	Type        string       `json:"type"`
	Title       string       `json:"title"`
	Status      int          `json:"status"`
	Code        string       `json:"code"`
	Detail      string       `json:"detail"`
	Instance    string       `json:"instance,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
}

// Error 让 Problem 实现 error。
func (p Problem) Error() string { return p.Code + ": " + p.Detail }

// ApplyResult 是策略创建/激活 API 的响应。
type ApplyResult struct {
	APIVersion        string       `json:"apiVersion"`
	ID                string       `json:"id,omitempty"`
	Revision          int64        `json:"revision,omitempty"`
	Hash              string       `json:"hash,omitempty"`
	Generation        uint64       `json:"generation,omitempty"`
	Status            string       `json:"status,omitempty"`
	AppliedGeneration uint64       `json:"applied_generation,omitempty"`
	RequiresRestart   bool         `json:"requires_restart,omitempty"`
	Warnings          []string     `json:"warnings,omitempty"`
	Diagnostics       []Diagnostic `json:"diagnostics,omitempty"`
}

// Capabilities 是数据面能力摘要；控制面必须按能力降级，不得假设。
// 见 docs/DESIGN.md §6.1、§6.4。
type Capabilities struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Proto       int      `json:"proto"`
	Generation  uint64   `json:"generation"`
	Features    []string `json:"features"`
	Tins        int      `json:"tins"`
	TinOrder    []uint8  `json:"tin_order,omitempty"`
	MaxRateBps  uint64   `json:"max_rate_bps,omitempty"`
	Limitations []string `json:"limitations,omitempty"`
}
