package event

import "testing"

func TestPublishDelivers(t *testing.T) {
	b := NewBus()
	ch := b.Subscribe(1)
	b.Publish(Event{Kind: "apply"})
	if got := <-ch; got.Kind != "apply" {
		t.Fatalf("got %+v", got)
	}
	b.Close()
}
