package policy

import (
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/rules"
)

func TestValidateWarnsShadowedRule(t *testing.T) {
	doc := validDoc()
	doc.Rules = []Rule{
		{
			ID: "broad", Priority: 20,
			Match:  Match{Apps: []string{"vpn"}, CIDRs: []string{"10.0.0.0/8"}},
			Action: Action{Class: "video"},
		},
		{
			ID: "narrow", Priority: 10,
			Match: Match{
				Apps:  []string{"vpn"},
				CIDRs: []string{"10.1.0.0/16"},
				Ports: []PortRange{{Proto: "tcp", From: 443, To: 443}},
			},
			Action: Action{Class: "best_effort"},
		},
		{
			ID: "different-app", Priority: 5,
			Match:  Match{Apps: []string{"other"}, CIDRs: []string{"10.1.0.0/16"}},
			Action: Action{Class: "bulk"},
		},
	}
	caps := apiv1.Capabilities{Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
	diags := Validate(doc, caps)
	foundShadow := false
	for _, d := range diags {
		if d.Code == "rule.shadowed" {
			foundShadow = true
			if d.Severity != "warning" || d.Path != "/rules/1" {
				t.Fatalf("unexpected shadow diagnostic: %+v", d)
			}
		}
	}
	if !foundShadow {
		t.Fatalf("missing rule.shadowed warning: %+v", diags)
	}

	// Equal priority is not a shadow (tie-break specificity wins), and a
	// narrower higher-priority rule does not cover a broader lower one.
	doc.Rules = []Rule{
		{ID: "narrow-high", Priority: 20, Match: Match{CIDRs: []string{"10.1.0.0/16"}}, Action: Action{Class: "video"}},
		{ID: "broad-low", Priority: 10, Match: Match{CIDRs: []string{"10.0.0.0/8"}}, Action: Action{Class: "bulk"}},
	}
	if diags := Validate(doc, caps); hasCode(diags, "rule.shadowed") {
		t.Fatalf("unexpected shadow warning: %+v", diags)
	}
}

func TestValidateDomainIDNAProtocolPortAndObserverWarning(t *testing.T) {
	doc := validDoc()
	doc.Rules = []Rule{
		{
			ID: "idna", Priority: 10,
			Match:  Match{Domains: []string{"BÜCHER.Example."}},
			Action: Action{Class: "best_effort"},
		},
		{
			ID: "mismatch", Priority: 5,
			Match: Match{
				Domains:   []string{"corp.example"},
				CIDRs:     []string{"10.0.0.0/8"},
				Protocols: []string{"tcp"},
				Ports:     []PortRange{{Proto: "udp", From: 53, To: 53}},
			},
			Action: Action{Class: "best_effort"},
		},
	}
	caps := apiv1.Capabilities{Name: "fwdstack", Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
	diags := Validate(doc, caps)
	if !hasCode(diags, "domain.requires_dns_observer") {
		t.Fatalf("missing domain.requires_dns_observer warning: %+v", diags)
	}
	if !hasCode(diags, "rule.protocol_port_mismatch") {
		t.Fatalf("missing rule.protocol_port_mismatch warning: %+v", diags)
	}
	if hasErrors(diags) {
		t.Fatalf("unexpected errors for valid IDNA domain: %+v", diags)
	}

	// Observer-capable dataplane suppresses the warning; IDNA domain compiles
	// to lowercase punycode ASCII.
	caps.Features = []string{"dns-observer"}
	if diags := Validate(doc, caps); hasCode(diags, "domain.requires_dns_observer") {
		t.Fatalf("dns-observer dataplane still warned: %+v", diags)
	}
	doc.Rules = doc.Rules[:1]
	compiled, diags := Compile(doc, caps)
	if hasErrors(diags) {
		t.Fatalf("compile errors: %+v", diags)
	}
	if len(compiled.Program.Rules) != 1 || len(compiled.Program.Rules[0].Match.Domains) != 1 ||
		compiled.Program.Rules[0].Match.Domains[0] != "xn--bcher-kva.example" {
		t.Fatalf("compiled IDNA domain = %+v", compiled.Program.Rules)
	}
}

func TestCompiledProgramFwMarkMapsToTin(t *testing.T) {
	doc := validDoc()
	doc.Rules = []Rule{
		{ID: "bulk", Priority: 1, Match: Match{Apps: []string{"backup"}}, Action: Action{Class: "bulk"}},
		{ID: "best", Priority: 2, Match: Match{Apps: []string{"web"}}, Action: Action{Class: "best_effort"}},
		{ID: "video", Priority: 3, Match: Match{Apps: []string{"meet"}}, Action: Action{Class: "video"}},
		{ID: "voice", Priority: 4, Match: Match{Apps: []string{"sip"}}, Action: Action{Class: "voice"}},
	}
	caps := apiv1.Capabilities{Name: "tuncake", Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
	compiled, diags := Compile(doc, caps)
	if hasErrors(diags) {
		t.Fatalf("compile errors: %+v", diags)
	}
	wantTin := map[string]uint8{"backup": 1, "web": 0, "meet": 2, "sip": 3}
	for pkg, want := range wantTin {
		rule, ok := compiled.Program.MatchRule(rules.MatchContext{
			Link: "wan0", Direction: apiv1.DirIngress,
			Owner: rules.Owner{Package: pkg, Source: "package"},
		})
		if !ok {
			t.Fatalf("package %q did not match", pkg)
		}
		if rule.FwMark == 0 {
			t.Fatalf("package %q compiled fwmark = 0", pkg)
		}
		tin, ok := rules.FwMarkToTin(rule.FwMark, caps.TinOrder)
		if !ok || tin != want {
			t.Fatalf("package %q fwmark %d -> tin %d,%v, want %d", pkg, rule.FwMark, tin, ok, want)
		}
	}
}
