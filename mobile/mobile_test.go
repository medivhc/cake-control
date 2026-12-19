package mobile

import (
	"path/filepath"
	"testing"
)

func TestStartStopLifecycle(t *testing.T) {
	if err := Stop(); err != nil {
		t.Fatalf("Stop before Start: %v", err)
	}
	if err := Start(""); err == nil {
		t.Fatal("Start with empty dbPath must fail")
	}
	db := filepath.Join(t.TempDir(), "state.db")
	if err := Start(db); err != nil {
		t.Fatal(err)
	}
	if err := Start(filepath.Join(t.TempDir(), "other.db")); err == nil {
		t.Fatal("double Start must fail")
	}
	if err := Stop(); err != nil {
		t.Fatal(err)
	}
	if err := Stop(); err != nil {
		t.Fatalf("idempotent Stop: %v", err)
	}
	if err := Start(db); err != nil {
		t.Fatalf("restart after Stop: %v", err)
	}
	if err := Stop(); err != nil {
		t.Fatal(err)
	}
}
