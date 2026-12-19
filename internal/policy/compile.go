package policy

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/rules"
)

const compilerVersion = "cake-control-policy/v1"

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
// 编译是纯函数：相同 (Document, Capabilities) 产生相同 Hash；不读文件、
// 不读时钟、不做 DNS 查询。CreatedAt/Generation/Revision 由调用方在激活时
// 填写，编译本身保持零值，便于 golden 测试。
func Compile(doc Document, caps Capabilities) (Compiled, []Diagnostic) {
	doc = normalizeDocument(doc)
	diags := Validate(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			return Compiled{}, diags
		}
	}

	out := Compiled{
		PolicyID: doc.ID,
		Links:    make(map[string]CompiledLink, len(doc.Links)),
		Autorate: make(map[string]AutorateConfig, len(doc.Links)),
	}
	orderCache := make(map[string][]uint8)
	warnedOrder := make(map[string]bool)
	for _, l := range doc.Links {
		order, source := resolveTinOrder(l.Shaper.TinMode, caps)
		orderCache[l.Shaper.TinMode] = order
		if source != "caps" && !warnedOrder[l.Shaper.TinMode] && l.Shaper.TinMode != "besteffort" {
			warnedOrder[l.Shaper.TinMode] = true
			code := "policy.tin_order_defaulted"
			msg := fmt.Sprintf("tin_mode %q has no matching data-plane tin_order; using the DESIGN default %v", l.Shaper.TinMode, order)
			if source == "default_unknown" {
				code = "policy.capabilities_unknown"
				msg = fmt.Sprintf("data-plane capabilities are unknown; using the DESIGN default tin_order %v for %q", order, l.Shaper.TinMode)
			}
			diags = addDiagnostic(diags, "warning", code, "/links", msg)
		}

		rate := l.Rate
		rateBits := rate.InitialBps
		if rateBits == 0 {
			if rate.MaxBps > 0 {
				rateBits = rate.MaxBps
			} else {
				rateBits = rate.MinBps
			}
		}
		ecn, wash := l.Shaper.ECN, l.Shaper.Wash
		overhead, mpu, limit := l.Shaper.Overhead, l.Shaper.MPU, l.Shaper.Limit
		var limitPtr *int
		if limit > 0 {
			limitPtr = &limit
		}
		var autorateIngress *bool
		switch rate.Autorate {
		case "cake-ingress", "hybrid":
			v := true
			autorateIngress = &v
		}
		out.Links[l.Link] = CompiledLink{
			Link:      l.Link,
			Direction: l.Direction,
			Rate:      rate,
			Shaper:    l.Shaper,
			Tuncake: TuncakeConfig{
				RateBits:        rateBits,
				TargetNS:        int64(rate.TargetMS) * int64(time.Millisecond),
				IntervalNS:      int64(rate.IntervalMS) * int64(time.Millisecond),
				TinMode:         l.Shaper.TinMode,
				FlowMode:        l.Shaper.FlowMode,
				ECN:             &ecn,
				Wash:            &wash,
				Overhead:        &overhead,
				MPU:             &mpu,
				ACKFilter:       l.Shaper.ACKFilter,
				Limit:           limitPtr,
				AutorateIngress: autorateIngress,
			},
			Fwdstack: FwdstackConfig{
				QueueKind:  "cake",
				QueueLimit: l.Shaper.Limit,
			},
		}
		out.Autorate[l.Link] = AutorateConfig{
			Mode:        rate.Autorate,
			MinBps:      rate.MinBps,
			MaxBps:      rate.MaxBps,
			InitialBps:  rate.InitialBps,
			Target:      time.Duration(rate.TargetMS) * time.Millisecond,
			Interval:    time.Duration(rate.IntervalMS) * time.Millisecond,
			RespectPeak: rate.PeakHold,
		}
	}

	compiledRules := compileRules(&diags, doc, orderCache)
	out.Program = rules.NewProgram(0, doc.ID, 0, compiledRules, apiv1.Action{Class: doc.Defaults.Class})

	docJSON, err := apiv1.CanonicalDocument(doc)
	if err != nil {
		diags = addDiagnostic(diags, "error", "policy.canonical", "/", fmt.Sprintf("canonical document: %v", err))
		return Compiled{}, diags
	}
	capsJSON, err := apiv1.CanonicalJSON(caps)
	if err != nil {
		diags = addDiagnostic(diags, "error", "policy.canonical", "/", fmt.Sprintf("canonical capabilities: %v", err))
		return Compiled{}, diags
	}
	h := sha256.New()
	h.Write([]byte(compilerVersion))
	h.Write([]byte{0})
	h.Write(docJSON)
	h.Write([]byte{0})
	h.Write(capsJSON)
	copy(out.Hash[:], h.Sum(nil))
	return out, diags
}

func compileRules(diags *[]Diagnostic, doc Document, orderCache map[string][]uint8) []rules.CompiledRule {
	type candidate struct {
		rule rules.CompiledRule
		spec int
		key  string
	}
	cands := make([]candidate, 0, len(doc.Rules))
	for _, r := range doc.Rules {
		if r.Enabled != nil && !*r.Enabled {
			continue
		}
		action := r.Action
		if action.Class == "" && action.Tin == nil {
			action.Class = doc.Defaults.Class
		}
		modes := linkModes(doc, "")
		if r.Match.Link != "" {
			for _, l := range doc.Links {
				if l.Link == r.Match.Link {
					modes = []string{l.Shaper.TinMode}
					break
				}
			}
		}
		mode := "besteffort"
		if len(modes) > 0 {
			mode = modes[0]
		}
		order := orderCache[mode]
		if order == nil {
			order, _ = resolveTinOrder(mode, Capabilities{})
		}
		fwmark, err := actionFwMark(action, mode, order)
		if err != nil {
			*diags = addDiagnostic(*diags, "error", "action.compile", "/rules/"+r.ID+"/action", err.Error())
			return nil
		}
		cr := rules.CompiledRule{
			RuleID:   r.ID,
			Priority: r.Priority,
			Match: rules.CompiledMatch{
				Apps:      append([]string(nil), r.Match.Apps...),
				Domains:   append([]string(nil), r.Match.Domains...),
				CIDRs:     append([]string(nil), r.Match.CIDRs...),
				Ports:     append([]apiv1.PortRange(nil), r.Match.Ports...),
				Protocols: append([]string(nil), r.Match.Protocols...),
				DSCP:      append([]uint8(nil), r.Match.DSCP...),
				Direction: r.Match.Direction,
				Link:      r.Match.Link,
			},
			Action: action,
			FwMark: fwmark,
		}
		cands = append(cands, candidate{
			rule: cr,
			spec: rules.Specificity(cr.Match),
			key:  canonicalKey(cr.Match) + "\x00" + actionKey(action),
		})
	}

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.rule.Priority != b.rule.Priority {
			return a.rule.Priority > b.rule.Priority
		}
		if a.spec != b.spec {
			return a.spec > b.spec
		}
		return a.rule.RuleID < b.rule.RuleID
	})

	seen := make(map[string]struct{}, len(cands))
	out := make([]rules.CompiledRule, 0, len(cands))
	for _, c := range cands {
		if _, dup := seen[c.key]; dup {
			continue
		}
		seen[c.key] = struct{}{}
		out = append(out, c.rule)
	}
	return out
}

func canonicalKey(v any) string {
	data, err := apiv1.CanonicalJSON(v)
	if err != nil {
		return ""
	}
	return string(data)
}

func actionFwMark(a Action, mode string, order []uint8) (uint32, error) {
	if a.Tin != nil {
		return tinToFwMark(*a.Tin, order)
	}
	class := strings.ToLower(strings.TrimSpace(a.Class))
	if class == "" {
		class = string(ClassBestEffort)
	}
	if raw, ok, err := parseRawFwMark(class, mode); ok {
		if err != nil {
			return 0, err
		}
		return raw, nil
	}
	return classToFwMark(Class(class), mode, order)
}
