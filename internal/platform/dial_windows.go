//go:build windows

package platform

import (
	"context"
	"net"
	"strings"

	"github.com/medivhc/cake-control/internal/pipe"
)

// DialLocal 连接平台本地控制端点：`\\.\pipe\...` 走 named pipe 客户端，
// 其他路径回退到 Windows Unix domain socket。
func DialLocal(ctx context.Context, endpoint string) (net.Conn, error) {
	if strings.HasPrefix(strings.ToLower(endpoint), `\\.\pipe\`) {
		return pipe.Dial(ctx, endpoint)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", endpoint)
}
