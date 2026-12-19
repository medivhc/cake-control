//go:build !windows

package pipe

import (
	"context"
	"errors"
	"net"
)

// ErrUnsupported 表示当前平台没有 Windows named pipe。
var ErrUnsupported = errors.New("pipe: Windows named pipes are only supported on windows")

// Listen 在非 Windows 平台显式拒绝，避免伪造本地端点。
func Listen(name string) (net.Listener, error) {
	_ = name
	return nil, ErrUnsupported
}

// IsPipe 在非 Windows 平台恒为 false。
func IsPipe(net.Conn) bool { return false }

// Dial 在非 Windows 平台显式拒绝。
func Dial(ctx context.Context, name string) (net.Conn, error) {
	_, _ = ctx, name
	return nil, ErrUnsupported
}
