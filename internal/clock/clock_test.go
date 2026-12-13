package clock

import (
	"testing"
	"time"
)

func TestVirtualClockFiresInDeadlineOrder(t *testing.T) {
	c := NewVirtual(time.Unix(0, 0))
	first := c.NewTimer(2 * time.Second)
	second := c.NewTimer(time.Second)

	c.Advance(time.Second)
	select {
	case <-first.C():
		t.Fatal("first timer fired too early")
	default:
	}
	<-second.C()

	c.Advance(time.Second)
	<-first.C()
}
