//go:build windows

package server

import (
	"net"

	"github.com/medivhc/cake-control/internal/pipe"
)

// ListenLocal 创建带 ACL 的 Windows named pipe 监听器。
func ListenLocal(path string) (net.Listener, error) {
	ln, err := pipe.Listen(path)
	if err != nil {
		return nil, err
	}
	return wrapPeerListener(ln), nil
}
