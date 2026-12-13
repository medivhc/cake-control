package clock

import "time"

// Clock 是控制面使用的时钟接口；所有超时、驻留与采样窗口都走这里。
type Clock interface {
	Now() time.Time
	Since(time.Time) time.Duration
	After(time.Duration) <-chan time.Time
	NewTimer(time.Duration) Timer
}

// Timer 是 Clock 的最小定时器接口。
type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

// System 使用真实的单调时钟。
type System struct{}

// New 返回生产时钟。
func New() Clock { return System{} }

// Now 实现 Clock。
func (System) Now() time.Time { return time.Now() }

// Since 实现 Clock。
func (System) Since(t time.Time) time.Duration { return time.Since(t) }

// After 实现 Clock。
func (System) After(d time.Duration) <-chan time.Time { return time.After(d) }

// NewTimer 实现 Clock。
func (System) NewTimer(d time.Duration) Timer { return systemTimer{t: time.NewTimer(d)} }

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time        { return s.t.C }
func (s systemTimer) Stop() bool                 { return s.t.Stop() }
func (s systemTimer) Reset(d time.Duration) bool { return s.t.Reset(d) }
