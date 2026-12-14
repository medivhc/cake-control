// Package control 是对外公共库 facade，供 gomobile/嵌入式调用。
//
// 导出签名只使用 api/v1 与 dataplane 公共类型，不泄漏 internal/*。
// 见 docs/DESIGN.md §3.3。
package control
