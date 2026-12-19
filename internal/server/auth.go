package server

import (
	"crypto/subtle"
	"net"
	"net/http"
)

// PeerAllowed 校验本地 socket 对端身份。
//
// Linux/Android Unix socket 使用 SO_PEERCRED：只接受同 UID 或 root 对端；
// Windows named pipe 由创建时的 ACL 限制，仅允许 Administrators /
// LocalSystem / 服务 SID 连接。其他平台或 nil 连接默认拒绝。
func PeerAllowed(conn net.Conn) bool {
	if conn == nil {
		return false
	}
	return peerAllowed(conn)
}

// authListener 在 Accept 阶段拒绝未认证的本地连接，避免把权限检查留给
// handler（也保持 handler 在 httptest 中可直接测试）。
type authListener struct {
	net.Listener
}

func (l authListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if PeerAllowed(c) {
			return c, nil
		}
		_ = c.Close()
	}
}

func wrapPeerListener(ln net.Listener) net.Listener {
	return authListener{Listener: ln}
}

// RequireBearer 是最小 Bearer token 中间件（用于显式 TCP 开发模式）。
func RequireBearer(next http.Handler, token string) http.Handler {
	if token == "" {
		// 没有显式 token 时默认拒绝，避免把“未启用认证”当成“已认证”。
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeProblem(w, http.StatusUnauthorized, problemUnauthorized)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		want := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeProblem(w, http.StatusUnauthorized, problemUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
