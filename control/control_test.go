package control

import (
	"context"
	"testing"

	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func TestNewRequiresDBPath(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("expected error for empty DBPath")
	}
}

func TestStateJSONShape(t *testing.T) {
	c, err := New(Options{DBPath: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	data, err := c.StateJSON()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("empty state")
	}
}

func TestActivatePolicyAppliesAndPersists(t *testing.T) {
	ctx := context.Background()
	dp := testutil.NewFakeDataPlane("tuncake")
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: dp})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	doc := testutil.Document()
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := c.ActivatePolicy(ctx, doc.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Generation != 1 || res.AppliedGeneration != 1 || res.Status != string(store.StatusApplied) {
		t.Fatalf("res = %+v", res)
	}
	active, err := c.store.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hash != active.DesiredHash || active.AppliedHash != active.DesiredHash {
		t.Fatalf("hash mismatch: result=%q desired=%q applied=%q", res.Hash, active.DesiredHash, active.AppliedHash)
	}
	if len(dp.Applied()) != 1 || dp.Applied()[0].Config.Tuncake == nil {
		t.Fatalf("applied = %+v", dp.Applied())
	}
	if active.Status != store.StatusApplied || active.PolicyID != doc.ID {
		t.Fatalf("active = %+v", active)
	}
}

func TestActivatePolicyRejectsInvalidRevision(t *testing.T) {
	ctx := context.Background()
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: testutil.NewFakeDataPlane("tuncake")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	doc := testutil.Document()
	doc.Links[0].Rate.MinBps = 1 // invalid rate
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivatePolicy(ctx, doc.ID, 1); err == nil {
		t.Fatal("invalid policy was activated")
	}
	if _, err := c.store.Active(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackPolicySelectsPreviousRevision(t *testing.T) {
	ctx := context.Background()
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: testutil.NewFakeDataPlane("tuncake")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	doc := testutil.Document()
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	doc.Name = "fixture-v2"
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivatePolicy(ctx, doc.ID, 2); err != nil {
		t.Fatal(err)
	}
	res, err := c.RollbackPolicy(ctx, doc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 1 || res.Generation != 2 {
		t.Fatalf("rollback res = %+v", res)
	}
	active, _ := c.store.Active(ctx)
	if active.Revision != 1 {
		t.Fatalf("active = %+v", active)
	}
}

func TestActivatePolicyZeroRevisionUsesLatest(t *testing.T) {
	ctx := context.Background()
	c, err := New(Options{DBPath: t.TempDir() + "/state.db", DataPlane: testutil.NewFakeDataPlane("tuncake")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	doc := testutil.Document()
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	doc.Name = "fixture-v2"
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := c.ActivatePolicy(ctx, doc.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 2 {
		t.Fatalf("revision = %d, want latest 2", res.Revision)
	}
}
