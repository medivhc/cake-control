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

func TestSystemClockAndVirtualControls(t *testing.T) {
	sys := New()
	start := sys.Now()
	if sys.Since(start) < 0 {
		t.Fatal("system Since moved backwards")
	}
	timer := sys.NewTimer(time.Hour)
	if !timer.Stop() {
		t.Fatal("live system timer Stop should report true")
	}
	if timer.Stop() {
		t.Fatal("second system timer Stop should report false")
	}

	zero := NewVirtual(time.Time{})
	if !zero.Now().Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("zero virtual clock now = %v", zero.Now().UTC())
	}
	zero.Advance(-time.Hour) // negative advance is clamped
	if !zero.Now().Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("negative advance changed now: %v", zero.Now().UTC())
	}
	ch := zero.After(5 * time.Second)
	zero.Advance(5 * time.Second)
	if got := <-ch; !got.Equal(time.Unix(5, 0).UTC()) {
		t.Fatalf("after fired at %v", got.UTC())
	}

	base := time.Unix(100, 0).UTC()
	clock := NewVirtual(base)
	tm := clock.NewTimer(time.Second)
	if !tm.Stop() {
		t.Fatal("Stop live timer should be true")
	}
	if tm.Stop() {
		t.Fatal("Stop removed timer should be false")
	}
	clock.Advance(time.Second)
	select {
	case <-tm.C():
		t.Fatal("stopped timer fired")
	default:
	}
	if tm.Reset(2 * time.Second) {
		t.Fatal("Reset of removed timer should report false")
	}
	if !tm.Reset(3 * time.Second) {
		t.Fatal("Reset of active timer should report true")
	}
	clock.Advance(2 * time.Second)
	select {
	case <-tm.C():
		t.Fatal("reset timer fired before new deadline")
	default:
	}
	clock.Advance(time.Second)
	if got := <-tm.C(); !got.Equal(base.Add(4 * time.Second)) {
		t.Fatalf("reset timer fired at %v", got.UTC())
	}
	clock.Set(base) // Set never moves backwards
	if !clock.Now().Equal(base.Add(4 * time.Second)) {
		t.Fatalf("Set moved clock backwards: %v", clock.Now().UTC())
	}
}
