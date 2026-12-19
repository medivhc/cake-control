//go:build !windows

package platform

import (
	"context"
	"net"
)

// DialLocal 连接平台本地控制端点（Unix domain socket）。
func DialLocal(ctx context.Context, endpoint string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", endpoint)
}
