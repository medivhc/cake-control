package server

import (
	"crypto/subtle"
	"net"
	"net/http"
)

// PeerAllowed 校验本地 socket 对端身份。
//
// TODO(W-14): Linux 用 SO_PEERCRED；Windows 用 pipe ACL；默认拒绝远程。
// W-02 仅返回 true，调用方不得据此宣称已认证。
func PeerAllowed(conn net.Conn) bool {
	_ = conn
	return true
}

// RequireBearer 是最小 Bearer token 中间件（用于显式 TCP 开发模式）。
func RequireBearer(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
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
