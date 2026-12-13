//go:build windows

package server

import (
	"net"
)

// ListenNamedPipe 预留给 Windows Service。
//
// TODO(W-14): 使用 github.com/Microsoft/go-winio 的 ListenPipe，并设置
// 仅 Administrators + NT SERVICE\cake-control 的 ACL。
func ListenNamedPipe(path string) (net.Listener, error) {
	_ = path
	return nil, errWindowsPipeNotImplemented
}
