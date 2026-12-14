// Package reconcile 把 desired policy 幂等地推到数据面，并维护 applied 代际。
//
// W-02 只有串行 ApplyOnce 骨架；W-11 填充退避、回滚、对账与单 goroutine 循环。
// 见 docs/DESIGN.md §2.3、§6.5。
package reconcile
