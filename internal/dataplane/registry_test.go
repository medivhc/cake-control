package dataplane

import (
	"context"
	"testing"

	"github.com/medivhc/cake-control/internal/testutil"
)

func TestRegistryAndSupervisor(t *testing.T) {
	dp := testutil.NewFakeDataPlane("tuncake")
	reg := NewRegistry()
	if err := reg.Register(dp); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(dp); err == nil {
		t.Fatal("expected duplicate error")
	}
	sup := NewSupervisor(testutil.NewVirtualClock(), dp)
	if err := sup.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := sup.State(); !st.Up || st.Name != "tuncake" {
		t.Fatalf("state = %+v", st)
	}
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
}
