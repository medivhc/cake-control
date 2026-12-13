package clock

import (
	"sort"
	"sync"
	"time"
)

// VirtualClock 是可手工推进的确定性时钟，供单测与回放使用。
// 见 docs/DESIGN.md §12.2。
type VirtualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*virtualTimer]struct{}
	seq    uint64
}

// NewVirtual 从给定时刻创建虚拟时钟；零值时间会被替换为 Unix epoch。
func NewVirtual(start time.Time) *VirtualClock {
	if start.IsZero() {
		start = time.Unix(0, 0).UTC()
	}
	return &VirtualClock{now: start, timers: make(map[*virtualTimer]struct{})}
}

// Now 实现 Clock。
func (c *VirtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Since 实现 Clock。
func (c *VirtualClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// After 实现 Clock。
func (c *VirtualClock) After(d time.Duration) <-chan time.Time { return c.NewTimer(d).C() }

// NewTimer 实现 Clock。
func (c *VirtualClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &virtualTimer{clock: c, ch: make(chan time.Time, 1), deadline: c.now.Add(d), seq: c.seq}
	c.timers[t] = struct{}{}
	return t
}

// Advance 把时钟向前推进 d，并按截止时间顺序触发到期定时器。
func (c *VirtualClock) Advance(d time.Duration) {
	if d < 0 {
		d = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)

	due := make([]*virtualTimer, 0, len(c.timers))
	for t := range c.timers {
		if !t.deadline.After(c.now) {
			due = append(due, t)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].deadline.Equal(due[j].deadline) {
			return due[i].seq < due[j].seq
		}
		return due[i].deadline.Before(due[j].deadline)
	})
	for _, t := range due {
		delete(c.timers, t)
		select {
		case t.ch <- c.now:
		default:
		}
	}
}

// Set 把时钟跳到指定时刻；不允许回拨。
func (c *VirtualClock) Set(t time.Time) {
	c.mu.Lock()
	delta := t.Sub(c.now)
	c.mu.Unlock()
	if delta < 0 {
		delta = 0
	}
	c.Advance(delta)
}

type virtualTimer struct {
	clock    *VirtualClock
	ch       chan time.Time
	deadline time.Time
	seq      uint64
	stopped  bool
}

func (t *virtualTimer) C() <-chan time.Time { return t.ch }

func (t *virtualTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.stopped {
		return false
	}
	t.stopped = true
	_, ok := t.clock.timers[t]
	delete(t.clock.timers, t)
	return ok
}

func (t *virtualTimer) Reset(d time.Duration) bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	_, existed := t.clock.timers[t]
	t.stopped = false
	t.deadline = t.clock.now.Add(d)
	t.clock.timers[t] = struct{}{}
	return existed
}
