package control

import (
	"context"
	"testing"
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
