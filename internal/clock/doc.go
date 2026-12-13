// Package clock 提供控制面唯一的单调时间来源。
//
// 生产使用 SystemClock；测试必须注入 VirtualClock，禁止 time.Sleep。
// 见 docs/DESIGN.md §1.3、§12.2。
package clock
