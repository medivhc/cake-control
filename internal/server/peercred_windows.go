//go:build windows

package server

import (
	"net"

	"github.com/medivhc/cake-control/internal/pipe"
)

// Windows 上 named pipe 的 ACL 在 CreateNamedPipe 时强制；只接受本包管道
// 实现创建的连接，其他 net.Conn 默认拒绝。
func peerAllowed(conn net.Conn) bool { return pipe.IsPipe(conn) }
