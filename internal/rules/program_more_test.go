package rules

import (
	"net/netip"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/clock"
)

func actionClass(c string) apiv1.Action { return apiv1.Action{Class: c} }

func TestProgramOrderingAndCrossDimensionMatch(t *testing.T) {
	rules := []CompiledRule{
		{RuleID: "cidr", Priority: 10, Match: CompiledMatch{CIDRs: []string{"10.0.0.0/8"}}, Action: actionClass("best_effort")},
		{RuleID: "port", Priority: 10, Match: CompiledMatch{Ports: []apiv1.PortRange{{Proto: "udp", From: 53, To: 53}}}, Action: actionClass("voice")},
		{RuleID: "specific", Priority: 30,
			Match: CompiledMatch{
				Apps: []string{"vpn"}, Domains: []string{"corp.example"},
				CIDRs:     []string{"10.0.0.0/8"},
				Ports:     []apiv1.PortRange{{Proto: "tcp", From: 443, To: 443}},
				Protocols: []string{"tcp"}, DSCP: []uint8{46},
				Direction: apiv1.DirIngress, Link: "wan0",
			},
			Action: actionClass("video")},
		{RuleID: "app-only", Priority: 20, Match: CompiledMatch{Apps: []string{"blocked"}}, Action: actionClass("bulk")},
	}
	p := NewProgram(7, "home", 3, rules, actionClass("best_effort"))
	if p.Apps["vpn"] != 0 || p.Apps["blocked"] != 1 {
		t.Fatalf("app index = %v", p.Apps)
	}
	if p.Domains.size() == 0 || p.CIDRs.size() == 0 {
		t.Fatal("indexes were not built")
	}
	base := MatchContext{
		Link: "wan0", Direction: apiv1.DirIngress, Proto: 6, Dst: "10.5.6.7", DPort: 443, DSCP: 46,
		Owner:     Owner{Package: "vpn", Source: "package"},
		DomainIPs: []string{"api.corp.example"},
	}
	got, ok := p.Match(base)
	if !ok || got.Class != "video" {
		t.Fatalf("specific match = %+v %v", got, ok)
	}
	rule, ok := p.MatchRule(base)
	if !ok || rule.RuleID != "specific" {
		t.Fatalf("MatchRule = %+v %v", rule, ok)
	}

	// Missing owner: app dimension fails, falls through to CIDR fallback and counts owner_miss once.
	missing := base
	missing.Owner = Owner{}
	got, _ = p.Match(missing)
	if got.Class != "best_effort" {
		t.Fatalf("missing owner match = %+v, want cidr fallback", got)
	}
	if p.OwnerMissCount() != 1 {
		t.Fatalf("owner_miss = %d, want 1", p.OwnerMissCount())
	}

	// Known but non-matching app is not an owner miss.
	wrong := base
	wrong.Owner = Owner{Package: "other", Source: "package"}
	got, _ = p.Match(wrong)
	if got.Class != "best_effort" {
		t.Fatalf("wrong owner match = %+v", got)
	}
	if p.OwnerMissCount() != 1 {
		t.Fatalf("owner_miss incremented for known app: %d", p.OwnerMissCount())
	}
	if p.DNSMissCount() != 0 {
		t.Fatalf("dns_miss = %d, want 0 (app short-circuited domain)", p.DNSMissCount())
	}

	// App-only rule is skipped when owner is unavailable (not misclassified as blocked).
	appOnly := MatchContext{Link: "wan0", Dst: "192.0.2.1"}
	got, _ = p.Match(appOnly)
	if got.Class != "best_effort" {
		t.Fatalf("app-only fallback = %+v, want default best_effort", got)
	}
	if p.OwnerMissCount() != 2 {
		t.Fatalf("owner_miss = %d, want 2", p.OwnerMissCount())
	}
	blocked := BaseActionTestContext("blocked")
	if got, _ := p.Match(blocked); got.Class != "bulk" {
		t.Fatalf("app-only hit = %+v, want bulk", got)
	}

	// Port/proto OR within one dimension.
	udp := MatchContext{Link: "wan0", Proto: 17, DPort: 53}
	if got, _ := p.Match(udp); got.Class != "voice" {
		t.Fatalf("udp port match = %+v", got)
	}
	icmp := MatchContext{Link: "wan0", Proto: 1}
	if got, _ := p.Match(icmp); got.Class != "best_effort" {
		t.Fatalf("icmp default = %+v", got)
	}

	// Wrong link/direction prevents the specific rule.
	egress := base
	egress.Direction = apiv1.DirEgress
	if got, _ := p.Match(egress); got.Class != "best_effort" {
		t.Fatalf("egress match = %+v", got)
	}
}

func BaseActionTestContext(pkg string) MatchContext {
	return MatchContext{Link: "wan0", Owner: Owner{Package: pkg, Source: "package"}}
}

func TestProgramDomainRuntimeAndExpiry(t *testing.T) {
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	p := NewProgramWithOptions(0, "home", 1, []CompiledRule{
		{RuleID: "corp", Priority: 20, Match: CompiledMatch{Domains: []string{"corp.example"}}, Action: actionClass("video")},
		{RuleID: "lan", Priority: 10, Match: CompiledMatch{CIDRs: []string{"10.0.0.0/8"}}, Action: actionClass("best_effort")},
	}, actionClass("bulk"), ProgramOptions{Clock: clk})
	var _ DNSObserver = p
	p.Observe("git.corp.example", []netip.Addr{netip.MustParseAddr("10.1.2.3")}, 30*time.Second)
	if p.RulesEpoch() == 0 {
		t.Fatal("rules epoch did not advance after DNS observe")
	}
	ctx := MatchContext{Dst: "10.1.2.3"}
	if got, _ := p.Match(ctx); got.Class != "video" {
		t.Fatalf("domain runtime match = %+v", got)
	}
	if rule, ok := p.MatchRule(ctx); !ok || rule.RuleID != "corp" {
		t.Fatalf("MatchRule = %+v %v", rule, ok)
	}
	clk.Advance(31 * time.Second)
	if got, _ := p.Match(ctx); got.Class != "best_effort" {
		t.Fatalf("expired domain match = %+v, want cidr fallback", got)
	}
	if p.DNSMissCount() == 0 {
		t.Fatal("dns_miss not counted for unresolved domain")
	}
}

func TestProgramCIDRIPv6PortsProtocolsAndDefaults(t *testing.T) {
	p := NewProgram(1, "home", 1, []CompiledRule{
		{RuleID: "v6broad", Priority: 5, Match: CompiledMatch{CIDRs: []string{"2001:db8::/32"}}, Action: actionClass("bulk")},
		{RuleID: "v6specific", Priority: 5, Match: CompiledMatch{CIDRs: []string{"2001:db8:1::/48"}}, Action: actionClass("video")},
		{RuleID: "port-any", Priority: 4, Match: CompiledMatch{Ports: []apiv1.PortRange{{Proto: "any", From: 1000, To: 2000}}}, Action: actionClass("voice")},
		{RuleID: "proto-port-mismatch", Priority: 3, Match: CompiledMatch{
			Protocols: []string{"tcp"}, Ports: []apiv1.PortRange{{Proto: "udp", From: 1, To: 65535}},
		}, Action: actionClass("bulk")},
		{RuleID: "dscp", Priority: 2, Match: CompiledMatch{DSCP: []uint8{10, 20}, Direction: apiv1.DirEgress, Link: "wan1"}, Action: actionClass("best_effort")},
	}, actionClass("best_effort"))

	if got, _ := p.Match(MatchContext{Dst: "2001:db8:1::9"}); got.Class != "video" {
		t.Fatalf("v6 specific = %+v, want video", got)
	}
	if got, _ := p.Match(MatchContext{Src: "2001:db8:2::9"}); got.Class != "bulk" {
		t.Fatalf("v6 broad = %+v, want bulk", got)
	}
	if got, _ := p.Match(MatchContext{Proto: 6, DPort: 1500}); got.Class != "voice" {
		t.Fatalf("port any = %+v, want voice", got)
	}
	if got, _ := p.Match(MatchContext{Proto: 6, DPort: 53, Direction: apiv1.DirEgress, Link: "wan1", DSCP: 20}); got.Class != "best_effort" {
		t.Fatalf("dscp match = %+v, want best_effort", got)
	}
	if rule, ok := p.MatchRule(MatchContext{Proto: 6, DPort: 53, Direction: apiv1.DirEgress, Link: "wan1", DSCP: 20}); !ok || rule.RuleID != "dscp" {
		t.Fatalf("dscp rule = %+v %v", rule, ok)
	}
	// protocols tcp + ports udp is disjoint (AND across dimensions).
	if rule, ok := p.MatchRule(MatchContext{Proto: 6, DPort: 53, DSCP: 99}); ok && rule.RuleID == "proto-port-mismatch" {
		t.Fatal("disjoint protocol/port rule matched tcp")
	}
	if rule, ok := p.MatchRule(MatchContext{Proto: 17, DPort: 53, DSCP: 99}); ok && rule.RuleID == "proto-port-mismatch" {
		t.Fatal("disjoint protocol/port rule matched udp")
	}
	// No rule matches -> default action, ok true.
	if got, ok := p.Match(MatchContext{DSCP: 7}); !ok || got.Class != "best_effort" {
		t.Fatalf("default = %+v %v", got, ok)
	}
	var nilP *Program
	if _, ok := nilP.Match(MatchContext{}); ok {
		t.Fatal("nil program matched")
	}
}

func TestProgramSamePrioritySortsBySpecificityThenID(t *testing.T) {
	p := NewProgram(0, "p", 1, []CompiledRule{
		{RuleID: "b", Priority: 5, Match: CompiledMatch{Apps: []string{"x"}}, Action: actionClass("bulk")},
		{RuleID: "a", Priority: 5, Match: CompiledMatch{Apps: []string{"x"}}, Action: actionClass("video")},
		{RuleID: "port", Priority: 5, Match: CompiledMatch{Ports: []apiv1.PortRange{{Proto: "tcp", From: 448, To: 448}}}, Action: actionClass("voice")},
		{RuleID: "catch", Priority: 5, Match: CompiledMatch{}, Action: actionClass("best_effort")},
	}, actionClass("bulk"))
	// Apps specificity 1001, ports 66, empty 0; app id "a" beats "b".
	if got, _ := p.Match(MatchContext{Owner: Owner{Package: "x"}}); got.Class != "video" {
		t.Fatalf("app id tie = %+v, want video", got)
	}
	if got, _ := p.Match(MatchContext{Proto: 6, DPort: 448}); got.Class != "voice" {
		t.Fatalf("port = %+v, want voice", got)
	}
	if got, _ := p.Match(MatchContext{}); got.Class != "best_effort" {
		t.Fatalf("catch = %+v, want best_effort", got)
	}
}

func TestFwMarkToTin(t *testing.T) {
	order := []uint8{1, 0, 2, 3}
	for mark, want := range map[uint32]uint8{1: 1, 2: 0, 3: 2, 4: 3} {
		got, ok := FwMarkToTin(mark, order)
		if !ok || got != want {
			t.Errorf("FwMarkToTin(%d) = %d,%v want %d", mark, got, ok, want)
		}
	}
	if _, ok := FwMarkToTin(0, order); ok {
		t.Fatal("mark 0 mapped")
	}
	if _, ok := FwMarkToTin(5, order); ok {
		t.Fatal("out of range mark mapped")
	}
}
