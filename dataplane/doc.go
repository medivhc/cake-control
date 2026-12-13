// Package dataplane 是控制面与 tun-cake/fwdstack 之间的公共契约。
//
// 本包只含版本化 DTO 与接口，不含任何 internal 类型；进程内 facade 与
// Unix admin 两条路径共用同一组类型。见 docs/DESIGN.md §6。
package dataplane
