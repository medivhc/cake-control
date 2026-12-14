package reconcile

import (
	"context"
	"testing"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func TestApplyOnceMarksApplied(t *testing.T) {
	clk := testutil.NewVirtualClock()
	dp := testutil.NewFakeDataPlane("tuncake")
	r := New(clk, []dataplane.DataPlane{dp}, nil, nil)

	err := r.ApplyOnce(context.Background(), 7, []dataplane.ApplyRequest{{
		Generation: 7, IdempotencyKey: "test:7",
		Config: dataplane.Config{Link: "wan0"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	st := r.Status()
	if st.AppliedGeneration != 7 || st.State != store.StatusApplied {
		t.Fatalf("status = %+v", st)
	}
	if len(dp.Applied()) != 1 {
		t.Fatalf("applied = %d", len(dp.Applied()))
	}
}
