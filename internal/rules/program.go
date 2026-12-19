package rules

import (
	"math/bits"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/clock"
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
	// DNS 保存 domain pattern→IP 运行时表；Observe 更新它并推进 Epoch。
	DNS *DomainTable

	ownerMiss uint64
	dnsMiss   uint64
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
	// DomainIPs 可携带与流关联的主机名或已解析 IP（反向 DNS/DNS 运行时）。
	DomainIPs []string
}

// ProgramOptions 是可选的 Program 构造选项（测试时钟/DNS 限制等）。
type ProgramOptions struct {
	Clock clock.Clock
	DNS   DomainTableOptions
}

// NewProgram 构造一个规则程序；按 (priority DESC, specificity DESC,
// id ASC) 稳定排序并建立 Apps/Domains/CIDRs 索引。
func NewProgram(epoch uint64, policyID string, revision int64, compiled []CompiledRule, def apiv1.Action) *Program {
	return NewProgramWithOptions(epoch, policyID, revision, compiled, def, ProgramOptions{})
}

// NewProgramWithOptions 同 NewProgram，但允许注入时钟/DNS 表配置。
func NewProgramWithOptions(epoch uint64, policyID string, revision int64, compiled []CompiledRule, def apiv1.Action, opts ProgramOptions) *Program {
	p := &Program{
		Epoch:    epoch,
		PolicyID: policyID,
		Revision: revision,
		Rules:    make([]CompiledRule, len(compiled)),
		Apps:     make(map[string]int),
		Domains:  newSuffixTrie(),
		CIDRs:    newCIDRTrie(),
		Default:  def,
	}
	copy(p.Rules, compiled)
	for i := range p.Rules {
		p.Rules[i].Match = normalizeCompiledMatch(p.Rules[i].Match)
	}
	sort.SliceStable(p.Rules, func(i, j int) bool {
		a, b := p.Rules[i], p.Rules[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		sa, sb := Specificity(a.Match), Specificity(b.Match)
		if sa != sb {
			return sa > sb
		}
		return a.RuleID < b.RuleID
	})
	patterns := make([]string, 0)
	seenPattern := make(map[string]struct{})
	for i := range p.Rules {
		r := &p.Rules[i]
		for _, app := range r.Match.Apps {
			if _, ok := p.Apps[app]; !ok {
				p.Apps[app] = i
			}
		}
		for _, d := range r.Match.Domains {
			_ = p.Domains.insert(d, i)
			if _, ok := seenPattern[d]; !ok {
				seenPattern[d] = struct{}{}
				patterns = append(patterns, d)
			}
		}
		for _, c := range r.Match.CIDRs {
			_ = p.CIDRs.insert(c, i)
		}
	}
	dnsOpts := opts.DNS
	if dnsOpts.Clock == nil {
		dnsOpts.Clock = opts.Clock
	}
	p.DNS = NewDomainTable(patterns, dnsOpts)
	return p
}

func normalizeCompiledMatch(m CompiledMatch) CompiledMatch {
	if len(m.Apps) > 0 {
		apps := make([]string, len(m.Apps))
		copy(apps, m.Apps)
		m.Apps = apps
	}
	if len(m.Domains) > 0 {
		ds := make([]string, len(m.Domains))
		for i, d := range m.Domains {
			if norm, err := NormalizeDomain(d); err == nil {
				ds[i] = norm
			} else {
				ds[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
			}
		}
		m.Domains = ds
	}
	if len(m.CIDRs) > 0 {
		m.CIDRs = append([]string(nil), m.CIDRs...)
	}
	if len(m.Ports) > 0 {
		ports := make([]apiv1.PortRange, len(m.Ports))
		for i, p := range m.Ports {
			p.Proto = strings.ToLower(strings.TrimSpace(p.Proto))
			ports[i] = p
		}
		m.Ports = ports
	}
	if len(m.Protocols) > 0 {
		protos := make([]string, len(m.Protocols))
		for i, p := range m.Protocols {
			protos[i] = strings.ToLower(strings.TrimSpace(p))
		}
		m.Protocols = protos
	}
	if len(m.DSCP) > 0 {
		m.DSCP = append([]uint8(nil), m.DSCP...)
	}
	return m
}

// Specificity 实现 DESIGN §4.4 的确定性整数具体度。
func Specificity(m CompiledMatch) int {
	spec := 0
	if len(m.Apps) > 0 {
		spec += 1000 + len(m.Apps)
	}
	if len(m.Domains) > 0 {
		maxLabels, maxLen := 0, 0
		for _, d := range m.Domains {
			norm := d
			if n, err := NormalizeDomain(d); err == nil {
				norm = n
			}
			labels := 1
			if norm != "" {
				labels = strings.Count(norm, ".") + 1
			}
			if labels > maxLabels {
				maxLabels = labels
			}
			if len(norm) > maxLen {
				maxLen = len(norm)
			}
		}
		spec += 100*maxLabels + maxLen/256
	}
	if len(m.CIDRs) > 0 {
		maxPrefix := 0
		for _, c := range m.CIDRs {
			if p, err := netip.ParsePrefix(c); err == nil && p.Bits() > maxPrefix {
				maxPrefix = p.Bits()
			}
		}
		spec += 100 + maxPrefix
	}
	if len(m.Ports) > 0 {
		best := 0
		for _, p := range m.Ports {
			size := int(p.To) - int(p.From) + 1
			if size < 1 {
				continue
			}
			width := bits.Len(uint(size - 1))
			score := 50 + (16 - width)
			if score > best {
				best = score
			}
		}
		spec += best
	}
	if len(m.DSCP) > 0 {
		spec += 10
	}
	if len(m.Protocols) > 0 {
		spec += 5
	}
	if m.Direction != "" {
		spec += 5
	}
	if m.Link != "" {
		spec += 5
	}
	return spec
}

// Observe 实现 DNSObserver：把 DNS 应答写入 DomainTable。
func (p *Program) Observe(qname string, addrs []netip.Addr, ttl time.Duration) {
	if p == nil || p.DNS == nil {
		return
	}
	p.DNS.Observe(qname, addrs, ttl)
}

// Close 实现 DNSObserver（关闭内部 DomainTable）。
func (p *Program) Close() error {
	if p == nil || p.DNS == nil {
		return nil
	}
	return p.DNS.Close()
}

// RulesEpoch 返回 program epoch 与 DNS 映射 epoch 之和。
func (p *Program) RulesEpoch() uint64 {
	if p == nil {
		return 0
	}
	var dnse uint64
	if p.DNS != nil {
		dnse = p.DNS.Epoch()
	}
	return p.Epoch + dnse
}

// OwnerMissCount 返回因 FlowOwner 缺失而跳过 app 维度的次数。
func (p *Program) OwnerMissCount() uint64 {
	if p == nil {
		return 0
	}
	return atomic.LoadUint64(&p.ownerMiss)
}

// DNSMissCount 返回 domain 维度未能解析/命中的次数。
func (p *Program) DNSMissCount() uint64 {
	if p == nil {
		return 0
	}
	return atomic.LoadUint64(&p.dnsMiss)
}

// ProgramStats 是规则匹配的可观测计数。
type ProgramStats struct {
	OwnerMiss uint64
	DNSMiss   uint64
}

// Stats 返回匹配计数快照。
func (p *Program) Stats() ProgramStats {
	if p == nil {
		return ProgramStats{}
	}
	return ProgramStats{
		OwnerMiss: atomic.LoadUint64(&p.ownerMiss),
		DNSMiss:   atomic.LoadUint64(&p.dnsMiss),
	}
}

// FwMarkToTin 按 tin_order 把 fwmark（1..N）映射回逻辑 tin。
// 见 docs/DESIGN.md §8.5：数据面 selectTin() 使用 fwmark-1 索引。
func FwMarkToTin(fwmark uint32, tinOrder []uint8) (uint8, bool) {
	if fwmark == 0 || int(fwmark) > len(tinOrder) {
		return 0, false
	}
	return tinOrder[fwmark-1], true
}

// Match 返回第一个命中的动作；未命中时返回 Default（ok=true）。
// 匹配按排序后的规则逐条进行：不同维度 AND、同一维度 OR；
// owner 缺失时跳过 app 维度并计数 owner_miss，domain 无法解析时计数 dns_miss。
func (p *Program) Match(ctx MatchContext) (apiv1.Action, bool) {
	if p == nil {
		return apiv1.Action{}, false
	}
	if r, ok := p.MatchRule(ctx); ok {
		return r.Action, true
	}
	return p.Default, true
}

// MatchRule 返回第一个命中的编译规则（包含 RuleID/FwMark/Action）；
// 未命中任何规则时 ok=false，调用方应回退 Default。
func (p *Program) MatchRule(ctx MatchContext) (CompiledRule, bool) {
	if p == nil {
		return CompiledRule{}, false
	}
	countedOwner, countedDNS := false, false
	addOwnerMiss := func() {
		if !countedOwner {
			countedOwner = true
			atomic.AddUint64(&p.ownerMiss, 1)
		}
	}
	addDNSMiss := func() {
		if !countedDNS {
			countedDNS = true
			atomic.AddUint64(&p.dnsMiss, 1)
		}
	}
	for i := range p.Rules {
		r := &p.Rules[i]
		m := &r.Match
		if m.Link != "" && m.Link != ctx.Link {
			continue
		}
		if m.Direction != "" && m.Direction != ctx.Direction {
			continue
		}
		if len(m.Apps) > 0 && !p.matchApps(m.Apps, ctx.Owner) {
			if ctx.Owner.Package == "" {
				addOwnerMiss()
			}
			continue
		}
		if len(m.Domains) > 0 {
			ok, miss := p.matchDomains(m.Domains, ctx)
			if !ok {
				if miss {
					addDNSMiss()
				}
				continue
			}
		}
		if len(m.CIDRs) > 0 && !matchCIDRs(m.CIDRs, ctx) {
			continue
		}
		if len(m.Ports) > 0 && !matchPorts(m.Ports, ctx) {
			continue
		}
		if len(m.Protocols) > 0 && !matchProtocols(m.Protocols, ctx.Proto) {
			continue
		}
		if len(m.DSCP) > 0 && !matchDSCP(m.DSCP, ctx.DSCP) {
			continue
		}
		return *r, true
	}
	return CompiledRule{}, false
}

func (p *Program) matchApps(apps []string, owner Owner) bool {
	pkg := owner.Package
	if pkg == "" {
		return false
	}
	for _, app := range apps {
		if app == pkg {
			return true
		}
	}
	return false
}

func (p *Program) matchDomains(domains []string, ctx MatchContext) (matched bool, miss bool) {
	// 1) 直接主机名（DomainIPs 中的主机名或 Dst/Src 不是 IP 时）做后缀匹配。
	hosts := make([]string, 0, len(ctx.DomainIPs)+2)
	ips := make([]netip.Addr, 0, len(ctx.DomainIPs)+2)
	addCandidate := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = normalizeAddr(a)
			if a.IsValid() {
				ips = append(ips, a)
			}
			return
		}
		hosts = append(hosts, s)
	}
	addCandidate(ctx.Dst)
	addCandidate(ctx.Src)
	for _, d := range ctx.DomainIPs {
		addCandidate(d)
	}
	for _, host := range hosts {
		if HostMatchesDomains(host, domains) {
			return true, false
		}
	}
	// 2) 通过 DomainTable 检查 DNS 运行时解析出的 domain→IP。
	if p.DNS != nil {
		for _, pattern := range domains {
			for _, ip := range ips {
				if p.DNS.ContainsIP(pattern, ip) {
					return true, false
				}
			}
		}
	}
	// 没有直接主机名命中：若存在 IP 但 DNS 表无绑定，同样记为 dns miss。
	return false, true
}

func matchCIDRs(cidrs []string, ctx MatchContext) bool {
	candidates := make([]netip.Addr, 0, len(ctx.DomainIPs)+2)
	add := func(s string) {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil {
			return
		}
		a = normalizeAddr(a)
		if a.IsValid() {
			candidates = append(candidates, a)
		}
	}
	add(ctx.Dst)
	add(ctx.Src)
	for _, d := range ctx.DomainIPs {
		add(d)
	}
	if len(candidates) == 0 {
		return false
	}
	for _, raw := range cidrs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		prefix = prefix.Masked()
		for _, a := range candidates {
			if prefix.Contains(a) {
				return true
			}
		}
	}
	return false
}

func flowProtoName(proto uint8) string {
	switch proto {
	case 6:
		return "tcp"
	case 17:
		return "udp"
	case 1:
		return "icmp"
	case 58:
		return "icmpv6"
	default:
		return ""
	}
}

func matchPorts(ports []apiv1.PortRange, ctx MatchContext) bool {
	flow := flowProtoName(ctx.Proto)
	for _, pr := range ports {
		switch strings.ToLower(pr.Proto) {
		case "", "any":
			if ctx.Proto != 0 && flow != "tcp" && flow != "udp" {
				continue
			}
		default:
			if flow != strings.ToLower(pr.Proto) {
				continue
			}
		}
		if uint32(ctx.DPort) >= uint32(pr.From) && uint32(ctx.DPort) <= uint32(pr.To) {
			return true
		}
	}
	return false
}

func matchProtocols(protos []string, proto uint8) bool {
	name := flowProtoName(proto)
	if name == "" {
		return false
	}
	for _, p := range protos {
		if strings.ToLower(p) == name {
			return true
		}
	}
	return false
}

func matchDSCP(set []uint8, dscp uint8) bool {
	for _, v := range set {
		if v == dscp {
			return true
		}
	}
	return false
}
