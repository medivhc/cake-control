package server

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"github.com/medivhc/cake-control/internal/config"
)

// Listen 根据运行时配置选择传输：
//   - cfg.Listen 非空且未配置 TLS：显式 loopback TCP 开发模式，强制 Bearer token；
//   - cfg.Listen 非空且配置 TLS：远程 mTLS 模式，强制校验客户端证书链 +
//     TLSAllowedClients ACL；若同时配置 AuthToken 则额外要求 Bearer token；
//   - 否则：平台本地端点（Unix socket / Windows named pipe），权限即认证。
//
// 返回的 handler 已按传输方式包装认证中间件；本地 socket 必须经
// ListenLocal 的 peercred/ACL 校验，不能直接暴露裸 handler。
func Listen(cfg config.Config, handler http.Handler) (net.Listener, http.Handler, error) {
	tr, err := ListenReloadable(cfg, handler)
	if err != nil {
		return nil, nil, err
	}
	return tr.Listener(), tr.Handler(), nil
}

type transportMode int

const (
	transportLocal transportMode = iota
	transportTCPPlain
	transportTCPTLS
)

type transportState struct {
	tlsConfig *tls.Config
	authToken string
}

// ReloadableTransport 是支持在线热轮换凭证的监听传输（W-20）。
// 仅 TCP/mTLS 模式的 tls_cert_file/tls_key_file/tls_client_ca_file/
// tls_allowed_clients 与 auth_token 可无重启热更新；变更在下次 TLS 握手或
// 后续 HTTP 请求生效（已建立连接/会话继续使用旧状态直至关闭）。
type ReloadableTransport struct {
	ln      net.Listener
	handler http.Handler
	base    http.Handler
	mode    transportMode
	listen  string
	socket  string
	state   atomic.Pointer[transportState]
}

// Listener 返回底层 listener（TLS 模式下已包装 tls.Listener）。
func (t *ReloadableTransport) Listener() net.Listener { return t.ln }

// Handler 返回已按当前传输模式包装动态认证中间件的 handler。
func (t *ReloadableTransport) Handler() http.Handler { return t.handler }

func classifyTransport(cfg config.Config) (transportMode, error) {
	if strings.TrimSpace(cfg.Listen) != "" {
		if cfg.TLSConfigured() {
			return transportTCPTLS, nil
		}
		return transportTCPPlain, nil
	}
	if cfg.TLSConfigured() {
		return 0, errors.New("server: TLS settings require listen")
	}
	return transportLocal, nil
}

func normalizedToken(token string) string {
	if strings.TrimSpace(token) == "" {
		return ""
	}
	return token
}

// ListenReloadable 创建支持 Reload 的传输。构造期行为与 Listen 完全一致。
func ListenReloadable(cfg config.Config, handler http.Handler) (*ReloadableTransport, error) {
	if handler == nil {
		return nil, errors.New("server: nil handler")
	}
	mode, err := classifyTransport(cfg)
	if err != nil {
		return nil, err
	}
	tr := &ReloadableTransport{
		base:   handler,
		mode:   mode,
		listen: strings.TrimSpace(cfg.Listen),
		socket: strings.TrimSpace(cfg.Socket),
	}
	switch mode {
	case transportTCPTLS:
		tlsCfg, err := serverTLSConfig(cfg)
		if err != nil {
			return nil, err
		}
		token := normalizedToken(cfg.AuthToken)
		tr.state.Store(&transportState{tlsConfig: tlsCfg, authToken: token})
		raw, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("server: listen tcp %s: %w", cfg.Listen, err)
		}
		baseTLS := &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				st := tr.state.Load()
				if st == nil || st.tlsConfig == nil {
					return nil, errors.New("server: TLS configuration unavailable")
				}
				return st.tlsConfig, nil
			},
		}
		tr.ln = tls.NewListener(raw, baseTLS)
		tr.handler = dynamicBearer(handler, &tr.state, false)
	case transportTCPPlain:
		if strings.TrimSpace(cfg.AuthToken) == "" {
			return nil, errors.New("server: TCP listen requires auth_token")
		}
		tr.state.Store(&transportState{authToken: cfg.AuthToken})
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("server: listen tcp %s: %w", cfg.Listen, err)
		}
		tr.ln = ln
		tr.handler = dynamicBearer(handler, &tr.state, true)
	default:
		socket := tr.socket
		if socket == "" {
			return nil, errors.New("server: socket path is required")
		}
		tr.state.Store(&transportState{})
		ln, err := ListenLocal(socket)
		if err != nil {
			return nil, err
		}
		tr.ln = ln
		tr.handler = handler
	}
	return tr, nil
}

// Reload 校验并原子切换传输凭证。失败时不改变当前生效配置（旧证书/ACL/
// token 继续有效）；变更 transport 模式/监听地址/本地 socket 仍要求重启。
func (t *ReloadableTransport) Reload(next config.Config) error {
	if t == nil {
		return errors.New("server: nil transport")
	}
	mode, err := classifyTransport(next)
	if err != nil {
		return err
	}
	if mode != t.mode {
		return errors.New("server: changing transport mode requires restart")
	}
	if strings.TrimSpace(next.Listen) != t.listen {
		return errors.New("server: changing listen address requires restart")
	}
	if mode == transportLocal && strings.TrimSpace(next.Socket) != t.socket {
		return errors.New("server: changing socket path requires restart")
	}
	switch mode {
	case transportTCPTLS:
		tlsCfg, err := serverTLSConfig(next)
		if err != nil {
			return err
		}
		t.state.Store(&transportState{
			tlsConfig: tlsCfg,
			authToken: normalizedToken(next.AuthToken),
		})
	case transportTCPPlain:
		if strings.TrimSpace(next.AuthToken) == "" {
			return errors.New("server: TCP listen requires auth_token")
		}
		t.state.Store(&transportState{authToken: next.AuthToken})
	default:
		if t.state.Load() != nil && t.state.Load().authToken != normalizedToken(next.AuthToken) {
			return errors.New("server: auth_token hot reload requires TCP listen")
		}
	}
	return nil
}

// dynamicBearer 按当前 state 中的 token 做 Bearer 校验；required=true 时
// token 为空或缺失均拒绝（TCP 开发模式），required=false 时仅 token 非空才要求
// （mTLS 可选叠加 Bearer）。
func dynamicBearer(next http.Handler, state *atomic.Pointer[transportState], required bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var token string
		if st := state.Load(); st != nil {
			token = st.authToken
		}
		if token == "" {
			if required {
				writeProblem(w, http.StatusUnauthorized, problemUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("Authorization")
		want := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeProblem(w, http.StatusUnauthorized, problemUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serverTLSConfig 加载服务端证书/客户端 CA 并构造强制 mTLS 的 TLS 配置。
// 客户端身份 ACL 在 VerifyConnection 中校验：证书 Subject.CommonName 或任一
// DNS SAN 必须精确出现在 tls_allowed_clients 中。
func serverTLSConfig(cfg config.Config) (*tls.Config, error) {
	certFile := strings.TrimSpace(cfg.TLSCertFile)
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	caFile := strings.TrimSpace(cfg.TLSClientCAFile)
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, errors.New("server: mTLS requires tls_cert_file, tls_key_file and tls_client_ca_file")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("server: load TLS cert/key: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("server: read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("server: client CA file contains no PEM certificates")
	}
	allowed := make(map[string]struct{}, len(cfg.TLSAllowedClients))
	for _, name := range cfg.TLSAllowedClients {
		name = strings.TrimSpace(name)
		if name != "" {
			allowed[name] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return nil, errors.New("server: mTLS requires tls_allowed_clients (ACL)")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
				return errors.New("server: client certificate chain not verified")
			}
			leaf := state.VerifiedChains[0][0]
			if _, ok := allowed[leaf.Subject.CommonName]; ok {
				return nil
			}
			for _, dns := range leaf.DNSNames {
				if _, ok := allowed[dns]; ok {
					return nil
				}
			}
			return fmt.Errorf("server: client certificate %q is not in tls_allowed_clients", leaf.Subject.CommonName)
		},
	}, nil
}
