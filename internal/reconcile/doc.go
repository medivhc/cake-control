// Package reconcile 把 desired policy 幂等地推到数据面，并维护 applied 代际。
//
// W-11 实现超时对账、逆序回滚、退避与状态持久化。
// 见 docs/DESIGN.md §2.3、§6.5。
package reconcile
