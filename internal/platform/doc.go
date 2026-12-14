// Package platform 抽象三平台差异：能力、默认路径与服务生命周期。
//
// 核心包不得出现 syscall/windows/android 常量；平台代码用 build tag 隔离。
// 见 docs/DESIGN.md §3.2、§9。
package platform
