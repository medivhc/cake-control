// Package server 提供 HTTP/JSON 控制端点（Unix socket / named pipe / 本机 TCP）。
// W-11 已填充业务端点与错误形状；W-14 接入 SO_PEERCRED/pipe ACL 与 TCP Bearer。
// 见 docs/DESIGN.md §10。
package server
