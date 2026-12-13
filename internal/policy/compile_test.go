package policy

import (
	"fmt"
	"math/rand"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

func hasCode(diags []Diagnostic, code string) bool {
	for _, d := range diags {
		if d.Code == code {
			return true
		}
	}
	return false
}

func validDoc() Document {
	return Document{
		APIVersion: APIVersion,
		ID:         "home",
		Name:       "home",
		Priority:   10,
		Links: []LinkPolicy{{
			Link:      "wan0",
			Direction: DirIngress,
			Rate:      RatePolicy{MinBps: 1_000_000, MaxBps: 100_000_000, InitialBps: 20_000_000, Autorate: "off", TargetMS: 5, IntervalMS: 100},
			Shaper:    ShaperPolicy{TinMode: "diffserv4", FlowMode: "triple", ACKFilter: "none"},
		}},
		Rules: []Rule{{
			ID:       "web",
			Priority: 10,
			Match:    Match{Domains: []string{"example.com"}},
			Action:   Action{Class: "best_effort"},
		}},
		Defaults: Defaults{Class: "best_effort"},
	}
}

func TestValidateAcceptsValidDocument(t *testing.T) {
	caps := apiv1.Capabilities{Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
	if diags := Validate(validDoc(), caps); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
}

func TestValidateCollectsMultipleErrors(t *testing.T) {
	doc := validDoc()
	doc.APIVersion = "v2"
	doc.ID = "Bad ID"
	doc.Name = ""
	doc.Priority = 200000
	doc.Links[0].Rate = RatePolicy{MinBps: 1, MaxBps: 0, Autorate: "hybrid", TargetMS: 200, IntervalMS: 100}
	doc.Links[0].Shaper = ShaperPolicy{TinMode: "bogus", FlowMode: "bogus", ACKFilter: "bogus", Overhead: 999, MPU: 70000, Limit: -1}
	doc.Links = append(doc.Links, doc.Links[0])
	doc.Rules = []Rule{{
		ID:       "",
		Priority: 200000,
		Match: Match{
			Domains:   []string{"*"},
			CIDRs:     []string{"10.0.0.1/8"},
			Ports:     []PortRange{{Proto: "sctp", From: 100, To: 50}},
			Protocols: []string{"sctp"},
			DSCP:      []uint8{64},
			Direction: "sideways",
			Link:      "missing",
		},
		Action: Action{Class: "video", Tin: intPtr(2), Drop: true},
	}}
	diags := Validate(doc, apiv1.Capabilities{})
	for _, code := range []string{
		"policy.api_version", "policy.id", "policy.name", "policy.priority",
		"link.min_bps", "link.unlimited_requires_off", "link.codel_window",
		"link.tin_mode", "link.flow_mode", "link.ack_filter", "link.overhead",
		"link.mpu", "link.limit", "link.duplicate",
		"rule.id", "rule.priority", "rule.domain", "rule.cidr_not_canonical",
		"rule.port_proto", "rule.port_range", "rule.protocol", "rule.dscp",
		"rule.direction", "rule.unknown_link", "action.class_tin_conflict",
		"action.unsupported",
	} {
		if !hasCode(diags, code) {
			t.Errorf("missing diagnostic %q in %+v", code, diags)
		}
	}
}

func TestValidateWarnsDuplicateMatch(t *testing.T) {
	doc := validDoc()
	doc.Rules = append(doc.Rules, Rule{
		ID:       "web2",
		Priority: 5,
		Match:    Match{Domains: []string{"EXAMPLE.COM."}},
		Action:   Action{Class: "bulk"},
	})
	diags := Validate(doc, apiv1.Capabilities{Tins: 4, TinOrder: []uint8{1, 0, 2, 3}})
	if !hasCode(diags, "rule.duplicate_match") {
		t.Fatalf("missing duplicate match warning: %+v", diags)
	}
}

func TestCompileIsDeterministicAndMapsFwMark(t *testing.T) {
	doc := validDoc()
	doc.Rules = []Rule{
		{ID: "bulk", Priority: 1, Match: Match{Apps: []string{"backup"}}, Action: Action{Class: "bulk"}},
		{ID: "best", Priority: 2, Match: Match{Apps: []string{"web"}}, Action: Action{Class: "best_effort"}},
		{ID: "video", Priority: 3, Match: Match{Apps: []string{"meet"}}, Action: Action{Class: "video"}},
		{ID: "voice", Priority: 4, Match: Match{Apps: []string{"sip"}}, Action: Action{Class: "voice"}},
	}
	caps := apiv1.Capabilities{Name: "tuncake", Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
	a, diags := Compile(doc, caps)
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	b, diags := Compile(doc, caps)
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics on second compile: %+v", diags)
	}
	if a.Hash != b.Hash {
		t.Fatalf("hash is not deterministic: %x != %x", a.Hash, b.Hash)
	}
	link, ok := a.Links["wan0"]
	if !ok {
		t.Fatal("missing compiled link")
	}
	if link.Tuncake.RateBits != 20_000_000 || link.Tuncake.TargetNS != 5_000_000 || link.Tuncake.IntervalNS != 100_000_000 {
		t.Fatalf("unexpected tuncake config: %+v", link.Tuncake)
	}
	want := map[string]uint32{"voice": 4, "video": 3, "best": 2, "bulk": 1}
	if len(a.Program.Rules) != 4 {
		t.Fatalf("compiled rules = %d", len(a.Program.Rules))
	}
	for _, r := range a.Program.Rules {
		if got := want[r.RuleID]; got != r.FwMark {
			t.Errorf("rule %s fwmark = %d, want %d", r.RuleID, r.FwMark, got)
		}
	}
}

func TestCompileRejectsMissingTinOrderForNonBestEffort(t *testing.T) {
	doc := validDoc()
	doc.Rules = []Rule{{
		ID: "voice", Priority: 1,
		Match:  Match{Apps: []string{"sip"}},
		Action: Action{Class: "voice"},
	}}
	_, diags := Compile(doc, apiv1.Capabilities{Tins: 4})
	if !hasCode(diags, "action.tin_order_missing") {
		t.Fatalf("missing tin_order diagnostic: %+v", diags)
	}
}

func TestCompileSkipsDisabledRules(t *testing.T) {
	doc := validDoc()
	disabled := false
	doc.Rules = append(doc.Rules, Rule{
		ID: "off", Enabled: &disabled,
		Match:  Match{Apps: []string{"unused"}},
		Action: Action{Class: "bulk"},
	})
	compiled, diags := Compile(doc, apiv1.Capabilities{Tins: 4, TinOrder: []uint8{1, 0, 2, 3}})
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	for _, r := range compiled.Program.Rules {
		if r.RuleID == "off" {
			t.Fatal("disabled rule was compiled")
		}
	}
}

func intPtr(v int) *int { return &v }

// TestValidateCompileNeverPanics exercises the DESIGN §2040 property: random
// documents must never panic, and successful compiles must be deterministic.
func TestValidateCompileNeverPanics(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	classes := []string{"", "bulk", "best_effort", "video", "voice", "bogus", "<raw:3>"}
	modes := []string{"besteffort", "diffserv3", "diffserv4", "diffserv8", "precedence", "bogus"}
	flows := []string{"none", "triple", "hosts", "bogus"}
	for i := 0; i < 300; i++ {
		doc := validDoc()
		doc.ID = []string{"", "home", "Bad ID", "x"}[r.Intn(4)]
		doc.Priority = r.Intn(300000) - 150000
		doc.Defaults.Class = classes[r.Intn(len(classes))]
		doc.Links[0].Shaper.TinMode = modes[r.Intn(len(modes))]
		doc.Links[0].Shaper.FlowMode = flows[r.Intn(len(flows))]
		doc.Links[0].Rate.MinBps = uint64(r.Intn(2_000_000_000))
		doc.Links[0].Rate.MaxBps = uint64(r.Intn(2_000_000_000))
		doc.Links[0].Rate.TargetMS = r.Intn(20)
		doc.Links[0].Rate.IntervalMS = r.Intn(200)
		doc.Rules = nil
		for j := 0; j < r.Intn(4); j++ {
			doc.Rules = append(doc.Rules, Rule{
				ID:       fmt.Sprintf("r%d", j),
				Priority: r.Intn(40) - 20,
				Match: Match{
					Domains: []string{[]string{"example.com", "", "*", "a..b"}[r.Intn(4)]},
					CIDRs:   []string{[]string{"10.0.0.0/8", "10.0.0.1/8", "bad"}[r.Intn(3)]},
				},
				Action: Action{Class: classes[r.Intn(len(classes))]},
			})
		}
		caps := apiv1.Capabilities{Tins: r.Intn(9)}
		if caps.Tins > 0 && r.Intn(2) == 0 {
			caps.TinOrder = randPerm(r, caps.Tins)
		}
		_ = Validate(doc, caps)
		a, diags := Compile(doc, caps)
		if hasErrors(diags) {
			continue
		}
		b, diags := Compile(doc, caps)
		if hasErrors(diags) {
			t.Fatalf("second compile failed: %+v", diags)
		}
		if a.Hash != b.Hash {
			t.Fatalf("non-deterministic hash for %+v", doc)
		}
	}
}

func hasErrors(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}

func randPerm(r *rand.Rand, n int) []uint8 {
	perm := r.Perm(n)
	out := make([]uint8, n)
	for i, v := range perm {
		out[i] = uint8(v)
	}
	return out
}
