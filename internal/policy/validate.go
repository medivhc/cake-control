package policy

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"unicode"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/rules"
)

var documentIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var ruleIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

func addDiagnostic(diags []Diagnostic, severity, code, path, message string) []Diagnostic {
	return append(diags, Diagnostic{
		Severity: severity,
		Code:     code,
		Path:     path,
		Message:  message,
	})
}

// Validate 一次性收集文档的全部语法/语义诊断。
// See docs/DESIGN.md §4.3. It never returns at the first error, so the API can
// show users every problem in one response.
func Validate(doc Document, caps Capabilities) []Diagnostic {
	doc = normalizeDocument(doc)
	var diags []Diagnostic
	addErr := func(code, path, format string, args ...any) {
		diags = addDiagnostic(diags, "error", code, path, fmt.Sprintf(format, args...))
	}
	addWarn := func(code, path, format string, args ...any) {
		diags = addDiagnostic(diags, "warning", code, path, fmt.Sprintf(format, args...))
	}

	if doc.APIVersion != APIVersion {
		addErr("policy.api_version", "/apiVersion", "apiVersion must be %q, got %q", APIVersion, doc.APIVersion)
	}
	if !documentIDRE.MatchString(doc.ID) {
		addErr("policy.id", "/id", "id must match %s", documentIDRE.String())
	}
	if strings.TrimSpace(doc.Name) == "" {
		addErr("policy.name", "/name", "name is required")
	}
	if doc.Priority < -100000 || doc.Priority > 100000 {
		addErr("policy.priority", "/priority", "priority %d is outside [-100000,100000]", doc.Priority)
	}

	declaredLinks := make(map[string]string, len(doc.Links)) // link -> tin_mode
	seenLinkDir := make(map[string]struct{}, len(doc.Links))
	for i, l := range doc.Links {
		path := fmt.Sprintf("/links/%d", i)
		if l.Link == "" {
			addErr("link.empty", path+"/link", "link name is required")
		}
		if l.Direction != DirIngress && l.Direction != DirEgress {
			addErr("link.direction", path+"/direction", "direction must be ingress or egress, got %q", l.Direction)
		}
		key := l.Link + "\x00" + string(l.Direction)
		if _, dup := seenLinkDir[key]; dup {
			addErr("link.duplicate", path, "duplicate link/direction %q/%q", l.Link, l.Direction)
		}
		seenLinkDir[key] = struct{}{}
		declaredLinks[l.Link] = l.Shaper.TinMode

		validateRate(&diags, doc, path+"/rate", l.Rate)
		validateShaper(&diags, caps, path+"/shaper", l.Shaper)
	}
	if len(doc.Links) == 0 {
		addErr("policy.no_links", "/links", "at least one link is required")
	}

	if doc.Autorate != nil {
		validateAutorate(&diags, doc, "/autorate", *doc.Autorate)
	}

	if doc.Defaults.Class != "" {
		for _, mode := range linkModes(doc, "") {
			validateClassForMode(&diags, caps, "/defaults/class", doc.Defaults.Class, mode)
		}
	}

	seenRuleID := make(map[string]struct{}, len(doc.Rules))
	seenMatch := make(map[string]string, len(doc.Rules)) // match key -> action key
	totalCIDRs, totalDomains := 0, 0
	for i, r := range doc.Rules {
		path := fmt.Sprintf("/rules/%d", i)
		if !ruleIDRE.MatchString(r.ID) {
			addErr("rule.id", path+"/id", "rule id must match %s", ruleIDRE.String())
		}
		if _, dup := seenRuleID[r.ID]; dup {
			addErr("rule.duplicate_id", path+"/id", "duplicate rule id %q", r.ID)
		}
		seenRuleID[r.ID] = struct{}{}
		if r.Priority < -100000 || r.Priority > 100000 {
			addErr("rule.priority", path+"/priority", "priority %d is outside [-100000,100000]", r.Priority)
		}
		validateMatch(&diags, doc, declaredLinks, path+"/match", r.Match)
		if len(r.Match.Protocols) > 0 && len(r.Match.Ports) > 0 && !portProtocolCompatible(r.Match.Ports, r.Match.Protocols) {
			addWarn("rule.protocol_port_mismatch", path+"/match/ports",
				"ports[].proto does not intersect protocols; the rule can never match a port")
		}
		// DESIGN §8.3：静态 CIDR 默认模式下 domain-only 规则需要 DNS observer。
		// 兼容既有契约：未声明数据面能力的空 caps 不告警；显式数据面能力
		// 未提供 dns-observer 时给 warning（非阻断，运行期按 dns_miss 降级）。
		if ruleEnabled(r) && len(r.Match.Domains) > 0 && len(r.Match.CIDRs) == 0 &&
			caps.Name != "" && !caps.HasFeature("dns-observer") && !caps.HasFeature("dns_observer") {
			addWarn("domain.requires_dns_observer", path+"/match/domains",
				"domain rule has no cidrs and dataplane %q does not advertise dns-observer; rule is skipped until DNS mappings are observed", caps.Name)
		}
		totalCIDRs += len(r.Match.CIDRs)
		totalDomains += len(r.Match.Domains)

		mode := ""
		if r.Match.Link != "" {
			mode = declaredLinks[r.Match.Link]
		}
		modes := linkModes(doc, mode)
		validateAction(&diags, caps, path+"/action", r.Action, modes)

		key := matchKey(r.Match)
		if prev, ok := seenMatch[key]; ok && prev != actionKey(r.Action) {
			addWarn("rule.duplicate_match", path+"/match",
				"another rule has the same normalized match with a different action")
		}
		seenMatch[key] = actionKey(r.Action)
	}

	// DESIGN §4.4.6：被更高优先级且 match 为超集的规则完全覆盖时给 warning。
	detectShadows(&diags, doc)
	if len(doc.Rules) > 10000 {
		addErr("policy.too_many_rules", "/rules", "document has %d rules, limit is 10000", len(doc.Rules))
	}
	if totalCIDRs > 100000 {
		addErr("policy.too_many_cidrs", "/rules", "document has %d CIDRs, limit is 100000", totalCIDRs)
	}
	if totalDomains > 100000 {
		addErr("policy.too_many_domains", "/rules", "document has %d domains, limit is 100000", totalDomains)
	}
	if data, err := apiv1.CanonicalDocument(doc); err == nil && len(data) > apiv1.MaxDocumentBytes {
		addErr("policy.too_large", "/", "canonical document is %d bytes, limit is %d", len(data), apiv1.MaxDocumentBytes)
	}
	return diags
}

func validateRate(diags *[]Diagnostic, doc Document, path string, r RatePolicy) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	switch r.Autorate {
	case "off", "cake-ingress", "codel", "hybrid":
	default:
		addErr("link.autorate", path+"/autorate", "unknown autorate mode %q", r.Autorate)
	}
	if r.MinBps < 8 {
		addErr("link.min_bps", path+"/min_bps", "min_bps must be >= 8, got %d", r.MinBps)
	}
	if r.MaxBps > 1_000_000_000_000 {
		addErr("link.max_bps", path+"/max_bps", "max_bps must be <= 1e12, got %d", r.MaxBps)
	}
	if r.MaxBps == 0 {
		if r.Autorate != "off" {
			addErr("link.unlimited_requires_off", path+"/max_bps", "max_bps=0 (unlimited) requires autorate=off")
		}
	} else if r.MinBps > r.MaxBps {
		addErr("link.rate_order", path, "min_bps %d must be <= max_bps %d", r.MinBps, r.MaxBps)
	}
	if r.InitialBps > 0 {
		if r.InitialBps < r.MinBps {
			addErr("link.initial_bps", path+"/initial_bps", "initial_bps %d must be >= min_bps %d", r.InitialBps, r.MinBps)
		}
		if r.MaxBps > 0 && r.InitialBps > r.MaxBps {
			addErr("link.initial_bps", path+"/initial_bps", "initial_bps %d must be <= max_bps %d", r.InitialBps, r.MaxBps)
		}
	}
	if r.TargetMS < 1 || r.TargetMS > 1000 {
		addErr("link.target_ms", path+"/target_ms", "target_ms must be in [1,1000], got %d", r.TargetMS)
	}
	if r.IntervalMS < 1 || r.IntervalMS > 10000 {
		addErr("link.interval_ms", path+"/interval_ms", "interval_ms must be in [1,10000], got %d", r.IntervalMS)
	}
	if r.TargetMS > 0 && r.IntervalMS > 0 && r.TargetMS > r.IntervalMS/2 {
		addErr("link.codel_window", path, "target_ms %d must be <= interval_ms/2 (%d)", r.TargetMS, r.IntervalMS/2)
	}
	_ = doc
}

func validateAutorate(diags *[]Diagnostic, doc Document, path string, a AutorateDoc) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	switch a.Mode {
	case "off", "cake-ingress", "codel", "hybrid":
	default:
		addErr("autorate.mode", path+"/mode", "unknown autorate mode %q", a.Mode)
	}
	if a.MinBps < 8 {
		addErr("autorate.min_bps", path+"/min_bps", "min_bps must be >= 8, got %d", a.MinBps)
	}
	if a.MaxBps > 0 && a.MinBps > a.MaxBps {
		addErr("autorate.rate_order", path, "min_bps %d must be <= max_bps %d", a.MinBps, a.MaxBps)
	}
	if a.TargetMS < 1 || a.TargetMS > 1000 {
		addErr("autorate.target_ms", path+"/target_ms", "target_ms must be in [1,1000], got %d", a.TargetMS)
	}
	if a.IntervalMS < 1 || a.IntervalMS > 10000 {
		addErr("autorate.interval_ms", path+"/interval_ms", "interval_ms must be in [1,10000], got %d", a.IntervalMS)
	}
	if a.TargetMS > 0 && a.IntervalMS > 0 && a.TargetMS > a.IntervalMS/2 {
		addErr("autorate.codel_window", path, "target_ms %d must be <= interval_ms/2 (%d)", a.TargetMS, a.IntervalMS/2)
	}
	_ = doc
}

func validateShaper(diags *[]Diagnostic, caps Capabilities, path string, s ShaperPolicy) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	switch s.TinMode {
	case "besteffort", "diffserv3", "diffserv4", "diffserv8", "precedence":
	default:
		addErr("link.tin_mode", path+"/tin_mode", "unknown tin_mode %q", s.TinMode)
	}
	switch s.FlowMode {
	case "none", "src", "dst", "hosts", "flows", "dual-src", "dual-dst", "triple":
	default:
		addErr("link.flow_mode", path+"/flow_mode", "unknown flow_mode %q", s.FlowMode)
	}
	switch s.ACKFilter {
	case "none", "filter", "aggressive":
	default:
		addErr("link.ack_filter", path+"/ack_filter", "unknown ack_filter %q", s.ACKFilter)
	}
	if s.Overhead < -256 || s.Overhead > 256 {
		addErr("link.overhead", path+"/overhead", "overhead %d is outside [-256,256]", s.Overhead)
	}
	if s.MPU < 0 || s.MPU > 65535 {
		addErr("link.mpu", path+"/mpu", "mpu %d is outside [0,65535]", s.MPU)
	}
	if s.Limit < 0 {
		addErr("link.limit", path+"/limit", "limit must be >= 0, got %d", s.Limit)
	}
	if n := tinCountForMode(s.TinMode); n > 0 && caps.Tins > 0 && caps.Tins < n {
		addErr("link.tin_mode_unsupported", path+"/tin_mode",
			"tin_mode %q needs %d tins, data plane has %d", s.TinMode, n, caps.Tins)
	}
	if caps.Tins > 0 && caps.TinOrder != nil && !validTinOrder(caps.TinOrder, caps.Tins) {
		addErr("link.tin_order_invalid", path+"/tin_mode",
			"capabilities tin_order must be a permutation of 0..%d", caps.Tins-1)
	}
}

func validateMatch(diags *[]Diagnostic, doc Document, declared map[string]string, path string, m Match) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	for i, app := range m.Apps {
		if err := validApp(app); err != nil {
			addErr("rule.app", fmt.Sprintf("%s/apps/%d", path, i), "%v", err)
		}
	}
	for i, domain := range m.Domains {
		if err := validDomain(domain); err != nil {
			addErr("rule.domain", fmt.Sprintf("%s/domains/%d", path, i), "%v", err)
		}
	}
	for i, cidr := range m.CIDRs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			addErr("rule.cidr", fmt.Sprintf("%s/cidrs/%d", path, i), "invalid CIDR %q: %v", cidr, err)
			continue
		}
		if p != p.Masked() {
			addErr("rule.cidr_not_canonical", fmt.Sprintf("%s/cidrs/%d", path, i), "CIDR %q is not canonical; use %s", cidr, p.Masked())
		}
	}
	for i, port := range m.Ports {
		p := fmt.Sprintf("%s/ports/%d", path, i)
		switch port.Proto {
		case "tcp", "udp", "any":
		default:
			addErr("rule.port_proto", p+"/proto", "proto must be tcp|udp|any, got %q", port.Proto)
		}
		if port.From > port.To {
			addErr("rule.port_range", p, "from %d must be <= to %d", port.From, port.To)
		}
	}
	for i, proto := range m.Protocols {
		switch proto {
		case "tcp", "udp", "icmp", "icmpv6":
		default:
			addErr("rule.protocol", fmt.Sprintf("%s/protocols/%d", path, i), "unknown protocol %q", proto)
		}
	}
	for i, dscp := range m.DSCP {
		if dscp > 63 {
			addErr("rule.dscp", fmt.Sprintf("%s/dscp/%d", path, i), "dscp %d is outside [0,63]", dscp)
		}
	}
	if m.Direction != "" && m.Direction != DirIngress && m.Direction != DirEgress {
		addErr("rule.direction", path+"/direction", "direction must be ingress or egress, got %q", m.Direction)
	}
	if m.Link != "" {
		if _, ok := declared[m.Link]; !ok {
			addErr("rule.unknown_link", path+"/link", "link %q is not declared in /links", m.Link)
		}
	}
	_ = doc
}

func validateAction(diags *[]Diagnostic, caps Capabilities, path string, a Action, modes []string) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	addWarn := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "warning", code, p, fmt.Sprintf(format, args...))
	}
	if a.Class != "" && a.Tin != nil {
		addErr("action.class_tin_conflict", path, "class and tin are mutually exclusive")
	}
	if a.Drop {
		addErr("action.unsupported", path+"/drop", "drop is not supported in the MVP")
	}
	if a.RateBps != nil {
		addErr("action.unsupported", path+"/rate_bps", "per-flow rate is not supported in the MVP")
	}
	if a.Mark != nil {
		addErr("action.unsupported", path+"/mark", "explicit mark is not supported in the MVP")
	}
	if a.Class == "" && a.Tin == nil {
		addWarn("action.empty", path, "empty action uses the policy default class")
		return
	}
	if a.Tin != nil {
		for _, mode := range modes {
			n := tinCountForMode(mode)
			if *a.Tin < 0 || *a.Tin >= n {
				addErr("action.tin", path+"/tin", "tin %d is outside [0,%d) for tin_mode %q", *a.Tin, n, mode)
			}
		}
	}
	if a.Class == "" {
		return
	}
	if raw, ok, err := parseRawFwMark(a.Class, modeOr(modes, "diffserv8")); ok {
		if err != nil {
			addErr("action.raw_fwmark", path+"/class", "%v", err)
		}
		_ = raw
		return
	}
	for _, mode := range modes {
		validateClassForMode(diags, caps, path+"/class", a.Class, mode)
	}
}

func validateClassForMode(diags *[]Diagnostic, caps Capabilities, path, class, mode string) {
	addErr := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "error", code, p, fmt.Sprintf(format, args...))
	}
	addWarn := func(code, p, format string, args ...any) {
		*diags = addDiagnostic(*diags, "warning", code, p, fmt.Sprintf(format, args...))
	}
	c := Class(class)
	tins, ok := classTins[mode]
	if !ok {
		addErr("action.unknown_tin_mode", path, "tin_mode %q is not supported", mode)
		return
	}
	if _, ok := tins[c]; !ok {
		addErr("action.unknown_class", path, "class %q is unsupported in tin_mode %q", class, mode)
		return
	}
	if c == ClassBestEffort {
		return
	}
	n := tinCountForMode(mode)
	switch {
	case caps.Tins == 0:
		addWarn("policy.capabilities_unknown", path, "data-plane capabilities are unknown; tin_order cannot be verified yet")
	case caps.Tins != n || !validTinOrder(caps.TinOrder, n):
		addErr("action.tin_order_missing", path,
			"tin_mode %q requires a valid tin_order from the data plane before class %q can be compiled", mode, class)
	}
}

func linkModes(doc Document, only string) []string {
	if only != "" {
		return []string{only}
	}
	seen := make(map[string]struct{}, len(doc.Links))
	var modes []string
	for _, l := range doc.Links {
		if _, ok := seen[l.Shaper.TinMode]; ok {
			continue
		}
		seen[l.Shaper.TinMode] = struct{}{}
		modes = append(modes, l.Shaper.TinMode)
	}
	if len(modes) == 0 {
		return []string{"besteffort"}
	}
	return modes
}

func modeOr(modes []string, fallback string) string {
	if len(modes) > 0 && modes[0] != "" {
		return modes[0]
	}
	return fallback
}

func validApp(s string) error {
	if s == "" {
		return fmt.Errorf("app name is empty")
	}
	if len(s) > 255 {
		return fmt.Errorf("app name %q is longer than 255 bytes", s)
	}
	for _, r := range s {
		if r == 0 || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("app name %q contains whitespace/control characters", s)
		}
	}
	return nil
}

func validDomain(s string) error {
	if s == "" {
		return fmt.Errorf("domain is empty")
	}
	norm, err := rules.NormalizeDomain(s)
	if err != nil {
		return err
	}
	if len(norm) > 253 {
		return fmt.Errorf("domain %q is longer than 253 bytes", s)
	}
	if strings.HasPrefix(norm, ".") || strings.HasSuffix(norm, ".") || strings.Contains(norm, "..") {
		return fmt.Errorf("domain %q has an empty label", s)
	}
	if strings.ContainsAny(norm, "*/ \t\r\n") {
		return fmt.Errorf("domain %q contains a forbidden character", s)
	}
	for _, label := range strings.Split(norm, ".") {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("domain %q has a label outside 1..63 bytes", s)
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return fmt.Errorf("domain %q has a label beginning/ending with '-'", s)
		}
		for _, r := range label {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
				return fmt.Errorf("domain %q has an invalid character %q", s, r)
			}
		}
	}
	return nil
}

func portProtocolCompatible(ports []PortRange, protocols []string) bool {
	protoSet := make(map[string]bool, len(protocols))
	for _, p := range protocols {
		protoSet[strings.ToLower(p)] = true
	}
	hasTransport := protoSet["tcp"] || protoSet["udp"]
	for _, p := range ports {
		switch strings.ToLower(p.Proto) {
		case "any":
			if hasTransport {
				return true
			}
		case "tcp", "udp":
			if protoSet[strings.ToLower(p.Proto)] {
				return true
			}
		}
	}
	return false
}

func detectShadows(diags *[]Diagnostic, doc Document) {
	for i, target := range doc.Rules {
		if !ruleEnabled(target) {
			continue
		}
		coverIdx := -1
		coverPriority := 0
		coverSpec := 0
		coverID := ""
		for j, h := range doc.Rules {
			if i == j || !ruleEnabled(h) {
				continue
			}
			if h.Priority <= target.Priority {
				continue
			}
			if !matchCovers(h.Match, target.Match) {
				continue
			}
			spec := matchSpecificity(h.Match)
			if coverIdx < 0 || h.Priority > coverPriority ||
				(h.Priority == coverPriority && spec > coverSpec) ||
				(h.Priority == coverPriority && spec == coverSpec && h.ID < coverID) {
				coverIdx = j
				coverPriority = h.Priority
				coverSpec = spec
				coverID = h.ID
			}
		}
		if coverIdx >= 0 {
			*diags = addDiagnostic(*diags, "warning", "rule.shadowed", fmt.Sprintf("/rules/%d", i),
				fmt.Sprintf("rule %q is fully shadowed by higher-priority rule %q", target.ID, doc.Rules[coverIdx].ID))
		}
	}
}

func ruleEnabled(r Rule) bool { return r.Enabled == nil || *r.Enabled }

// matchCovers reports whether every flow matching narrow also matches wide.
func matchCovers(wide, narrow Match) bool {
	if len(wide.Apps) > 0 {
		if len(narrow.Apps) == 0 {
			return false
		}
		set := make(map[string]bool, len(wide.Apps))
		for _, a := range wide.Apps {
			set[a] = true
		}
		for _, a := range narrow.Apps {
			if !set[a] {
				return false
			}
		}
	}
	if len(wide.Domains) > 0 {
		if len(narrow.Domains) == 0 {
			return false
		}
		for _, nd := range narrow.Domains {
			covered := false
			for _, wd := range wide.Domains {
				if rules.DomainSuffixMatch(wd, nd) {
					covered = true
					break
				}
			}
			if !covered {
				return false
			}
		}
	}
	if len(wide.CIDRs) > 0 {
		if len(narrow.CIDRs) == 0 {
			return false
		}
		for _, nc := range narrow.CIDRs {
			np, err := netip.ParsePrefix(nc)
			if err != nil {
				return false
			}
			np = np.Masked()
			covered := false
			for _, wc := range wide.CIDRs {
				wp, err := netip.ParsePrefix(wc)
				if err != nil {
					continue
				}
				wp = wp.Masked()
				if wp.Addr().BitLen() != np.Addr().BitLen() {
					continue
				}
				if wp.Bits() <= np.Bits() && wp.Contains(np.Addr()) {
					covered = true
					break
				}
			}
			if !covered {
				return false
			}
		}
	}
	if len(wide.Ports) > 0 {
		if len(narrow.Ports) == 0 {
			return false
		}
		for _, np := range narrow.Ports {
			covered := false
			for _, wp := range wide.Ports {
				if portRangeCovers(wp, np) {
					covered = true
					break
				}
			}
			if !covered {
				return false
			}
		}
	}
	if len(wide.Protocols) > 0 {
		if len(narrow.Protocols) == 0 {
			return false
		}
		set := make(map[string]bool, len(wide.Protocols))
		for _, p := range wide.Protocols {
			set[strings.ToLower(p)] = true
		}
		for _, p := range narrow.Protocols {
			if !set[strings.ToLower(p)] {
				return false
			}
		}
	}
	if len(wide.DSCP) > 0 {
		if len(narrow.DSCP) == 0 {
			return false
		}
		set := make(map[uint8]bool, len(wide.DSCP))
		for _, d := range wide.DSCP {
			set[d] = true
		}
		for _, d := range narrow.DSCP {
			if !set[d] {
				return false
			}
		}
	}
	if wide.Direction != "" && wide.Direction != narrow.Direction {
		return false
	}
	if wide.Link != "" && wide.Link != narrow.Link {
		return false
	}
	return true
}

func protoRangeCovers(wide, narrow string) bool {
	wide, narrow = strings.ToLower(wide), strings.ToLower(narrow)
	if wide == "" || wide == "any" {
		return true
	}
	if narrow == "" || narrow == "any" {
		return false
	}
	return wide == narrow
}

func portRangeCovers(wide, narrow PortRange) bool {
	if !protoRangeCovers(wide.Proto, narrow.Proto) {
		return false
	}
	return wide.From <= narrow.From && wide.To >= narrow.To
}
