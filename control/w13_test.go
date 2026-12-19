package control

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/testutil"
)

func TestActivatePolicyBuildsRuleProgramAndObservesDNS(t *testing.T) {
	ctx := context.Background()
	caps := apiv1.Capabilities{
		Name: "tuncake", Version: "test", Proto: 1, Tins: 4,
		TinOrder: []uint8{1, 0, 2, 3},
	}
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithCapabilities(caps))
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: dp})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	if c.ObserveDNS("api.corp.example", []netip.Addr{netip.MustParseAddr("10.1.2.3")}, 30*time.Second) {
		t.Fatal("ObserveDNS reported success with no active program")
	}
	if c.RulesEpoch() != 0 {
		t.Fatalf("RulesEpoch before activation = %d, want 0", c.RulesEpoch())
	}

	doc := testutil.Document()
	doc.Rules = []apiv1.Rule{{
		ID: "corp", Priority: 10,
		Match:  apiv1.Match{Domains: []string{"corp.example"}},
		Action: apiv1.Action{Class: "best_effort"},
	}}
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := c.ActivatePolicy(ctx, doc.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	foundWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "flow-rules") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("missing unsupported rule-enforcement warning: %+v", res.Warnings)
	}
	if !c.ObserveDNS("api.corp.example", []netip.Addr{netip.MustParseAddr("10.1.2.3")}, 30*time.Second) {
		t.Fatal("ObserveDNS failed after activation")
	}
	if c.RulesEpoch() == 0 {
		t.Fatal("RulesEpoch did not advance after DNS observation")
	}
	ownerMiss, dnsMiss := c.RuleMissCounts()
	if ownerMiss != 0 || dnsMiss != 0 {
		t.Fatalf("unexpected rule miss counts owner=%d dns=%d", ownerMiss, dnsMiss)
	}
}
