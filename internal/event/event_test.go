package event

import (
	"testing"
	"time"
)

func TestPublishDelivers(t *testing.T) {
	b := NewBus()
	ch := b.Subscribe(1)
	b.Publish(Event{Kind: "apply"})
	got := <-ch
	if got.Kind != "apply" || got.At.IsZero() {
		t.Fatalf("got %+v", got)
	}
	b.Close()
}

func TestBusObserverUnsubscribeAndCloseSemantics(t *testing.T) {
	b := NewBus()
	ch := b.Subscribe(-1)
	b.Subscribe(1) // second active subscriber
	var seen []string
	b.SetObserver(func(e Event) { seen = append(seen, e.Kind) })
	at := time.Unix(10, 0)
	b.Publish(Event{Kind: "first", At: at})
	if len(seen) != 1 || seen[0] != "first" {
		t.Fatalf("observer saw %v", seen)
	}
	select {
	case got := <-ch:
		t.Fatalf("unbuffered subscriber unexpectedly received %+v", got)
	default:
	}

	b.Unsubscribe(ch)
	b.Unsubscribe(ch) // idempotent; already removed
	b.Publish(Event{Kind: "second"})
	if len(seen) != 2 || seen[1] != "second" {
		t.Fatalf("observer saw %v", seen)
	}

	b.SetObserver(nil)
	b.Close()
	b.Close() // idempotent
	late := b.Subscribe(1)
	if _, ok := <-late; ok {
		t.Fatal("subscribe after close must return closed channel")
	}
	b.Publish(Event{Kind: "dropped"})
	if len(seen) != 2 {
		t.Fatalf("observer called after close: %v", seen)
	}
}
