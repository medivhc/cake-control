// Package fwdstack 负责把控制面拥有的队列配置渲染到 fwdstack YAML。
//
// MVP 为 render_only：原子写 + 备份 + requires_restart；见 docs/DESIGN.md §6.3。
package fwdstack
