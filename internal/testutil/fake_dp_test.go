package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/medivhc/cake-control/dataplane"
)

func TestMinimalApplyWithVirtualClock(t *testing.T) {
	clk := NewVirtualClock()
	dp := NewFakeDataPlane("tuncake")
	ctx := context.Background()

	res, err := dp.Apply(ctx, dataplane.ApplyRequest{
		Generation:     1,
		IdempotencyKey: "test:1",
		Config:         dataplane.Config{Link: "wan0", Direction: "ingress"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.AppliedGeneration != 1 {
		t.Fatalf("result = %+v", res)
	}

	clk.Advance(250 * time.Millisecond)
	snap, err := dp.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Generation != 1 || len(dp.Applied()) != 1 {
		t.Fatalf("snapshot=%+v applied=%d", snap, len(dp.Applied()))
	}
}
