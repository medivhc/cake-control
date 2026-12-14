// Package dataplane 负责数据面注册、连接监督与适配器总装。
//
// 公共契约在仓库根 dataplane/；本包不得把 internal 类型暴露给 server。
// 见 docs/DESIGN.md §3.1、§6.2。
package dataplane
