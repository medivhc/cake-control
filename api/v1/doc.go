// Package apiv1 定义 cake-control 对外 wire 类型与版本常量。
//
// 这里是 JSON/HTTP/gomobile 的共同边界：字段名、枚举与错误形状以本包为准。
// 语义校验与编译在 internal/policy；本包只负责类型、编解码和 RFC 7807
// 问题对象。见 docs/DESIGN.md §4.1、§10.1。
package apiv1
