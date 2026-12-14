package telemetry

import (
	"fmt"
	"io"
	"sync"

	"github.com/medivhc/cake-control/dataplane"
)

// Collector 保存最近一次不可变快照。
// TODO(W-15): 实现 ring buffer、1m rollup、降采样与事件聚合。
type Collector struct {
	mu   sync.RWMutex
	last dataplane.Snapshot
	seen bool
}

// New 创建采集器。
func New() *Collector { return &Collector{} }

// Observe 记录一次快照。
func (c *Collector) Observe(s dataplane.Snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = s
	c.seen = true
}

// Latest 返回最近快照；尚无快照时 ok=false。
func (c *Collector) Latest() (dataplane.Snapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last, c.seen
}

// Prometheus 输出最小可用指标文本。
// TODO(W-15): 按 docs/DESIGN.md §11.1 补齐全部指标与标签。
func (c *Collector) Prometheus(w io.Writer, version, commit string) {
	snap, ok := c.Latest()
	up := 0
	if ok {
		up = 1
	}
	fmt.Fprintf(w, "# HELP cake_control_up 控制面是否已拿到数据面快照。\n")
	fmt.Fprintf(w, "# TYPE cake_control_up gauge\n")
	fmt.Fprintf(w, "cake_control_up %d\n", up)
	fmt.Fprintf(w, "# HELP cake_control_build_info 构建信息。\n")
	fmt.Fprintf(w, "# TYPE cake_control_build_info gauge\n")
	fmt.Fprintf(w, "cake_control_build_info{version=%q,commit=%q} 1\n", version, commit)
	if ok {
		fmt.Fprintf(w, "cake_control_generation{scope=\"applied\"} %d\n", snap.Generation)
	}
}
