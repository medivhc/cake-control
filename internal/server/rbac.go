package server

import (
	"crypto/x509"
	"net/http"
	"sync/atomic"
)

// clientIdentity 按与 ACL 相同的顺序选出客户端身份：先 Subject.CommonName，
// 再按证书 DNS SAN 顺序取第一个命中 tls_allowed_clients 的名字（W-24）。
func clientIdentity(leaf *x509.Certificate, allowed map[string]struct{}) string {
	if leaf == nil {
		return ""
	}
	if cn := leaf.Subject.CommonName; cn != "" {
		if _, ok := allowed[cn]; ok {
			return cn
		}
	}
	for _, name := range leaf.DNSNames {
		if name == "" {
			continue
		}
		if _, ok := allowed[name]; ok {
			return name
		}
	}
	return ""
}

// enforceRBAC 在 mTLS 模式按当前传输状态中的 tls_rbac 规则检查每个 HTTP
// 请求（W-24）。未配置规则时直接放行保持 W-18 行为；配置后未知身份/未匹配
// 的方法或路径 fail-closed 返回 403 auth.rbac_forbidden。每个请求读取当前
// 状态，因此 SIGHUP 轮换 RBAC 对已建立连接的下一个请求生效。
func enforceRBAC(next http.Handler, state *atomic.Pointer[transportState]) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := state.Load()
		if st == nil || st.rbac == nil {
			next.ServeHTTP(w, r)
			return
		}
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			writeProblem(w, http.StatusForbidden, problemForbidden)
			return
		}
		leaf := r.TLS.VerifiedChains[0][0]
		identity := clientIdentity(leaf, st.allowed)
		if identity == "" || !st.rbac.Allowed(identity, r.Method, r.URL.Path) {
			writeProblem(w, http.StatusForbidden, problemForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
