//go:build !windows

package server

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// ListenLocal 在 Unix socket 上监听并设置 0600 权限，同时按 SO_PEERCRED
// 校验每个接入连接。遗留的已关闭 socket 文件会被替换；活动 socket 报错。
func ListenLocal(socket string) (net.Listener, error) {
	if socket == "" {
		return nil, errors.New("server: socket path is required")
	}
	if dir := filepath.Dir(socket); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("server: create socket dir: %w", err)
		}
	}
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("server: %s exists and is not a socket", socket)
		}
		// 若无人监听则是上次异常退出的残留 socket；仍在服务则保留并让
		// net.Listen 返回明确的地址占用错误。
		c, dialErr := net.Dial("unix", socket)
		if dialErr == nil {
			_ = c.Close()
			return nil, fmt.Errorf("server: socket %s is already in use", socket)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return nil, fmt.Errorf("server: socket %s exists and cannot be probed: %w", socket, dialErr)
		}
		if err := os.Remove(socket); err != nil {
			return nil, fmt.Errorf("server: remove stale socket %s: %w", socket, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("server: stat socket: %w", err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("server: listen unix %s: %w", socket, err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(socket)
		return nil, fmt.Errorf("server: chmod socket 0600: %w", err)
	}
	return wrapPeerListener(ln), nil
}
