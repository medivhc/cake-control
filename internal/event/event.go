package event

import (
	"sync"
	"time"
)

// Event 是进程内事件。
type Event struct {
	At         time.Time
	Kind       string
	Severity   string
	Generation uint64
	Link       string
	Message    string
}

// Bus 是带缓冲、非阻塞发布的事件总线。
type Bus struct {
	mu       sync.Mutex
	subs     map[chan Event]struct{}
	observer func(Event)
	closed   bool
}

// NewBus 创建事件总线。
func NewBus() *Bus { return &Bus{subs: make(map[chan Event]struct{})} }

// Subscribe 返回一个缓冲通道；调用方负责在退出时 Unsubscribe。
func (b *Bus) Subscribe(buffer int) <-chan Event {
	if buffer < 0 {
		buffer = 0
	}
	ch := make(chan Event, buffer)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(ch)
		return ch
	}
	b.subs[ch] = struct{}{}
	return ch
}

// Unsubscribe 移除并关闭通道。
func (b *Bus) Unsubscribe(ch <-chan Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		if sub == ch {
			delete(b.subs, sub)
			close(sub)
			return
		}
	}
}

// SetObserver 设置同步事件观察者（用于 telemetry 聚合）；observer 在总线锁外
// 调用，不得阻塞或反向调用 Publish。nil 清除观察者。
func (b *Bus) SetObserver(fn func(Event)) {
	b.mu.Lock()
	b.observer = fn
	b.mu.Unlock()
}

// Publish 非阻塞地广播事件；慢订阅者会丢事件而不是阻塞 apply。
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	obs := b.observer
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
	b.mu.Unlock()
	if obs != nil {
		obs(e)
	}
}

// Close 关闭所有订阅。
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for ch := range b.subs {
		close(ch)
		delete(b.subs, ch)
	}
}
