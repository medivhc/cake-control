package policy

import (
	"strings"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/rules"
)

// normalizeDocument applies the W-01 defaults without mutating the caller's
// document. Validation and compilation both use this form so diagnostics and
// hashes see the same field values.
func normalizeDocument(doc Document) Document {
	d := Default()
	out := Document{
		APIVersion: doc.APIVersion,
		ID:         doc.ID,
		Name:       doc.Name,
		Priority:   doc.Priority,
		Defaults:   doc.Defaults,
	}
	if out.Defaults.Class == "" {
		out.Defaults.Class = string(d.Class)
	}
	out.Defaults.Class = strings.ToLower(out.Defaults.Class)

	respectPeak := d.RespectPeak
	if doc.Autorate != nil && doc.Autorate.RespectPeak != nil {
		respectPeak = *doc.Autorate.RespectPeak
	}
	out.Links = make([]LinkPolicy, len(doc.Links))
	for i, l := range doc.Links {
		n := l
		rateWasEmpty := l.Rate == RatePolicy{}
		if n.Rate.Autorate == "" {
			n.Rate.Autorate = d.Autorate
		}
		if n.Rate.MinBps == 0 {
			n.Rate.MinBps = d.MinBps
		}
		// A zero max_bps is meaningful only when the whole rate block was
		// omitted; an explicit 0 with autorate enabled is rejected by Validate.
		if n.Rate.MaxBps == 0 && rateWasEmpty {
			n.Rate.MaxBps = d.MaxBps
		}
		if n.Rate.TargetMS == 0 {
			n.Rate.TargetMS = d.TargetMS
		}
		if n.Rate.IntervalMS == 0 {
			n.Rate.IntervalMS = d.IntervalMS
		}
		if !n.Rate.PeakHold {
			// RatePolicy.respect_peak 是 bool（omitempty），无法区分省略与
			// 显式 false；W-12 起按 DESIGN §7.5 默认 true，策略级
			// autorate.respect_peak=false 可用于全局关闭。
			n.Rate.PeakHold = respectPeak
		}
		if n.Shaper.TinMode == "" {
			n.Shaper.TinMode = "besteffort"
		}
		n.Shaper.TinMode = strings.ToLower(n.Shaper.TinMode)
		if n.Shaper.FlowMode == "" {
			n.Shaper.FlowMode = "none"
		}
		n.Shaper.FlowMode = strings.ToLower(n.Shaper.FlowMode)
		if n.Shaper.ACKFilter == "" {
			n.Shaper.ACKFilter = "none"
		}
		n.Shaper.ACKFilter = strings.ToLower(n.Shaper.ACKFilter)
		out.Links[i] = n
	}

	if doc.Autorate != nil {
		a := *doc.Autorate
		if a.Mode == "" {
			a.Mode = d.Autorate
		}
		if a.MinBps == 0 {
			a.MinBps = d.MinBps
		}
		if a.MaxBps == 0 {
			a.MaxBps = d.MaxBps
		}
		if a.TargetMS == 0 {
			a.TargetMS = d.TargetMS
		}
		if a.IntervalMS == 0 {
			a.IntervalMS = d.IntervalMS
		}
		out.Autorate = &a
	}

	out.Rules = make([]Rule, len(doc.Rules))
	for i, r := range doc.Rules {
		n := r
		n.Match = normalizeMatch(r.Match)
		n.Action = normalizeAction(r.Action)
		out.Rules[i] = n
	}
	return out
}

func normalizeMatch(m Match) Match {
	out := m
	if len(m.Apps) > 0 {
		out.Apps = append([]string(nil), m.Apps...)
	}
	if len(m.Domains) > 0 {
		out.Domains = make([]string, len(m.Domains))
		for i, d := range m.Domains {
			// DESIGN §8.3：小写、IDNA ASCII、去尾点；非法值保留可诊断形式，
			// 由 Validate 报 rule.domain。
			if norm, err := rules.NormalizeDomain(d); err == nil {
				out.Domains[i] = norm
			} else {
				out.Domains[i] = strings.TrimSuffix(strings.TrimSpace(d), ".")
			}
		}
	}
	if len(m.CIDRs) > 0 {
		out.CIDRs = append([]string(nil), m.CIDRs...)
	}
	if len(m.Ports) > 0 {
		out.Ports = append([]PortRange(nil), m.Ports...)
		for i := range out.Ports {
			out.Ports[i].Proto = strings.ToLower(out.Ports[i].Proto)
		}
	}
	if len(m.Protocols) > 0 {
		out.Protocols = make([]string, len(m.Protocols))
		for i, p := range m.Protocols {
			out.Protocols[i] = strings.ToLower(p)
		}
	}
	if len(m.DSCP) > 0 {
		out.DSCP = append([]uint8(nil), m.DSCP...)
	}
	return out
}

func normalizeAction(a Action) Action {
	out := a
	out.Class = strings.ToLower(strings.TrimSpace(a.Class))
	return out
}

func actionKey(a Action) string {
	data, err := apiv1.CanonicalJSON(a)
	if err != nil {
		return ""
	}
	return string(data)
}

func matchKey(m Match) string {
	data, err := apiv1.CanonicalJSON(m)
	if err != nil {
		return ""
	}
	return string(data)
}
