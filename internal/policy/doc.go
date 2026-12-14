// Package policy 是策略模型、默认值、校验与编译的纯逻辑层。
//
// 本包不依赖 store/数据面，可以单独测试与回放；对外 wire 类型来自
// api/v1，避免“API 一套、编译器另一套”。见 docs/DESIGN.md §4。
package policy
