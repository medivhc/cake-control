package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/medivhc/cake-control/internal/config"
)

// Listen 根据运行时配置选择传输：
//   - cfg.Listen 非空：显式 loopback TCP 开发模式，强制 Bearer token；
//   - 否则：平台本地端点（Unix socket / Windows named pipe），权限即认证。
//
// 返回的 handler 已按传输方式包装认证中间件；本地 socket 必须经
// ListenLocal 的 peercred/ACL 校验，不能直接暴露裸 handler。
func Listen(cfg config.Config, handler http.Handler) (net.Listener, http.Handler, error) {
	if handler == nil {
		return nil, nil, errors.New("server: nil handler")
	}
	if strings.TrimSpace(cfg.Listen) != "" {
		if strings.TrimSpace(cfg.AuthToken) == "" {
			return nil, nil, errors.New("server: TCP listen requires auth_token")
		}
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, nil, fmt.Errorf("server: listen tcp %s: %w", cfg.Listen, err)
		}
		return ln, RequireBearer(handler, cfg.AuthToken), nil
	}
	socket := strings.TrimSpace(cfg.Socket)
	if socket == "" {
		return nil, nil, errors.New("server: socket path is required")
	}
	ln, err := ListenLocal(socket)
	if err != nil {
		return nil, nil, err
	}
	return ln, handler, nil
}
