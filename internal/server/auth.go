package server

import (
	"crypto/subtle"
	"net"
	"net/http"
)

// PeerAllowed 校验本地 socket 对端身份。
//
// W-11 保持默认拒绝：W-14 完成 SO_PEERCRED / named pipe ACL 之前，不暴露
// 任何本地 socket，也不把占位值当成“已认证”。
func PeerAllowed(conn net.Conn) bool {
	_ = conn
	return false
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
