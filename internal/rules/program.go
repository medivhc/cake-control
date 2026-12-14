package rules

import (
	apiv1 "github.com/medivhc/cake-control/api/v1"
)

// Program 是已排序、可无锁读取的规则程序。
// 见 docs/DESIGN.md §8.4。
type Program struct {
	Epoch    uint64
	PolicyID string
	Revision int64
	Rules    []CompiledRule
	Apps     map[string]int
	Domains  *suffixTrie
	CIDRs    *cidrTrie
	Default  apiv1.Action
}

// CompiledRule 是单条规则在 Program 中的形态。
type CompiledRule struct {
	RuleID   string
	Priority int
	Match    CompiledMatch
	Action   apiv1.Action
	// FwMark 是按当前 tin_order 逆映射后的 fwmark；0 表示未设置。
	FwMark uint32
}

// CompiledMatch 是规范化后的匹配条件。
type CompiledMatch struct {
	Apps      []string
	Domains   []string
	CIDRs     []string
	Ports     []apiv1.PortRange
	Protocols []string
	DSCP      []uint8
	Direction apiv1.Direction
	Link      string
}

// MatchContext 由数据面在流建立时构造。
type MatchContext struct {
	Link         string
	Direction    apiv1.Direction
	Proto        uint8
	Src, Dst     string
	SPort, DPort uint16
	DSCP         uint8
	Owner        Owner
	DomainIPs    []string
}

// NewProgram 构造一个规则程序。
// TODO(W-13): 按 (priority DESC, specificity DESC, id ASC) 排序并建立索引。
func NewProgram(epoch uint64, policyID string, revision int64, compiled []CompiledRule, def apiv1.Action) *Program {
	return &Program{Epoch: epoch, PolicyID: policyID, Revision: revision, Rules: compiled, Default: def}
}

// Match 返回第一个命中的动作；未命中时返回 Default。
//
// TODO(W-13): 实现 app→domain→CIDR→port→DSCP→default 的有序匹配。
func (p *Program) Match(ctx MatchContext) (apiv1.Action, bool) {
	_ = ctx
	if p == nil {
		return apiv1.Action{}, false
	}
	return p.Default, true
}
