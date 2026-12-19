package store

import (
	"context"
	"testing"
	"time"
)

func TestListEventsAfterCursorOrderingAndLimit(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(100, 0).UTC()
	for i, code := range []string{"e1", "e2", "e3", "e4"} {
		if err := db.AppendEvent(ctx, Event{
			At: base.Add(time.Duration(i) * time.Second), Severity: "info",
			Code: code, Message: code, DetailJSON: "{}",
		}); err != nil {
			t.Fatal(err)
		}
	}

	var _ EventResumer = db
	got, err := db.ListEventsAfter(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("after 0 len = %d", len(got))
	}
	for i, want := range []string{"e1", "e2", "e3", "e4"} {
		if got[i].ID != int64(i+1) || got[i].Code != want {
			t.Fatalf("after 0[%d] = %+v", i, got[i])
		}
	}

	got, err = db.ListEventsAfter(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 2 || got[1].ID != 3 {
		t.Fatalf("after 1 limit 2 = %+v", got)
	}

	got, err = db.ListEventsAfter(ctx, 9, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("after max = %+v", got)
	}

	if _, err := db.ListEventsAfter(ctx, -5, 0); err != nil {
		t.Fatalf("negative cursor should clamp to 0: %v", err)
	}
}
