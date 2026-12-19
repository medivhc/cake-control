//go:build windows

package server

import "net"

// ListenNamedPipe 创建带 ACL 的 Windows named pipe 监听器（兼容 W-02 API）。
func ListenNamedPipe(path string) (net.Listener, error) {
	return ListenLocal(path)
}
