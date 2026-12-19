package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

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
	crls      map[string]*x509.RevocationList
	allowed   map[string]struct{}
	rbac      *config.TLSRBAC
}

// ReloadableTransport 是支持在线热轮换凭证的监听传输（W-20/W-23）。
// 仅 TCP/mTLS 模式的 tls_cert_file/tls_key_file/tls_client_ca_file/
// tls_crl_file/tls_allowed_clients 与 auth_token 可无重启热更新；变更在下次
// TLS 握手或后续 HTTP 请求生效。W-23 起已建立连接的下一个请求也会按当前
// CRL 校验客户端证书。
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
	if len(cfg.TLSRBAC) > 0 && !cfg.TLSConfigured() {
		return 0, errors.New("server: tls_rbac requires mTLS")
	}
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

func normalizedAllowedClients(cfg config.Config) map[string]struct{} {
	allowed := make(map[string]struct{}, len(cfg.TLSAllowedClients))
	for _, name := range cfg.TLSAllowedClients {
		name = strings.TrimSpace(name)
		if name != "" {
			allowed[name] = struct{}{}
		}
	}
	return allowed
}

func compileTLSRBAC(cfg config.Config) (*config.TLSRBAC, error) {
	if len(cfg.TLSRBAC) == 0 {
		return nil, nil
	}
	return config.CompileTLSRBAC(cfg.TLSRBAC, cfg.TLSAllowedClients)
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
		tlsCfg, crls, err := serverTLSConfig(cfg)
		if err != nil {
			return nil, err
		}
		rbac, err := compileTLSRBAC(cfg)
		if err != nil {
			return nil, err
		}
		token := normalizedToken(cfg.AuthToken)
		tr.state.Store(&transportState{
			tlsConfig: tlsCfg, authToken: token, crls: crls,
			allowed: normalizedAllowedClients(cfg), rbac: rbac,
		})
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
		tr.handler = dynamicBearer(enforceCRL(enforceRBAC(handler, &tr.state), &tr.state), &tr.state, false)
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
		tlsCfg, crls, err := serverTLSConfig(next)
		if err != nil {
			return err
		}
		rbac, err := compileTLSRBAC(next)
		if err != nil {
			return err
		}
		t.state.Store(&transportState{
			tlsConfig: tlsCfg,
			authToken: normalizedToken(next.AuthToken),
			crls:      crls,
			allowed:   normalizedAllowedClients(next),
			rbac:      rbac,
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

// serverTLSConfig 加载服务端证书/客户端 CA/可选 CRL 并构造强制 mTLS 的 TLS
// 配置。客户端身份 ACL 在 VerifyConnection 中校验：证书 Subject.CommonName
// 或任一 DNS SAN 必须精确出现在 tls_allowed_clients 中。配置 tls_crl_file 时
// 还要求 CRL 由客户端 CA 签名且在有效期内；被吊销或未被 CRL 覆盖的客户端
// 证书在握手阶段即被拒绝（W-23）。
func serverTLSConfig(cfg config.Config) (*tls.Config, map[string]*x509.RevocationList, error) {
	certFile := strings.TrimSpace(cfg.TLSCertFile)
	keyFile := strings.TrimSpace(cfg.TLSKeyFile)
	caFile := strings.TrimSpace(cfg.TLSClientCAFile)
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, nil, errors.New("server: mTLS requires tls_cert_file, tls_key_file and tls_client_ca_file")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("server: load TLS cert/key: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, nil, fmt.Errorf("server: read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, nil, errors.New("server: client CA file contains no PEM certificates")
	}
	caCerts, err := parsePEMCertificates(caPEM)
	if err != nil || len(caCerts) == 0 {
		return nil, nil, errors.New("server: client CA file contains no PEM certificates")
	}
	allowed := make(map[string]struct{}, len(cfg.TLSAllowedClients))
	for _, name := range cfg.TLSAllowedClients {
		name = strings.TrimSpace(name)
		if name != "" {
			allowed[name] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return nil, nil, errors.New("server: mTLS requires tls_allowed_clients (ACL)")
	}
	var crls map[string]*x509.RevocationList
	if crlFile := strings.TrimSpace(cfg.TLSCRLFile); crlFile != "" {
		crls, err = loadCRLFile(crlFile, caCerts, time.Now())
		if err != nil {
			return nil, nil, err
		}
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
				return errors.New("server: client certificate chain not verified")
			}
			chain := state.VerifiedChains[0]
			leaf := chain[0]
			if len(crls) > 0 {
				var issuer *x509.Certificate
				if len(chain) > 1 {
					issuer = chain[1]
				}
				if err := checkClientCert(leaf, issuer, crls, time.Now()); err != nil {
					return fmt.Errorf("server: %w", err)
				}
			}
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
	}
	return tlsCfg, crls, nil
}

// parsePEMCertificates 解析 CA 文件里的 CERTIFICATE PEM 块（忽略其他块）。
func parsePEMCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("invalid certificate: %w", err)
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

// loadCRLFile 解析 PEM "X509 CRL"（可多个）或单个 DER CRL，校验其由配置的
// 客户端 CA 签发且当前处于 [thisUpdate, nextUpdate) 有效期内（W-23）。
// 返回的 map 以签发该 CRL 的 CA 证书指纹为键，避免同 Subject 的不同 CA
// 混淆 CRL 覆盖范围。
func loadCRLFile(path string, caCerts []*x509.Certificate, now time.Time) (map[string]*x509.RevocationList, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("server: read tls_crl_file: %w", err)
	}
	crls, err := parseCRLs(data)
	if err != nil {
		return nil, fmt.Errorf("server: parse tls_crl_file: %w", err)
	}
	out := make(map[string]*x509.RevocationList, len(crls))
	for _, rl := range crls {
		signer, err := verifyCRL(rl, caCerts, now)
		if err != nil {
			return nil, fmt.Errorf("server: invalid tls_crl_file: %w", err)
		}
		issuer := crlKey(signer)
		if _, dup := out[issuer]; dup {
			return nil, errors.New("server: invalid tls_crl_file: duplicate CRL for issuer")
		}
		out[issuer] = rl
	}
	return out, nil
}

func crlKey(ca *x509.Certificate) string {
	sum := sha256.Sum256(ca.Raw)
	return string(sum[:])
}

func parseCRLs(data []byte) ([]*x509.RevocationList, error) {
	var crls []*x509.RevocationList
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if !strings.Contains(block.Type, "CRL") {
			continue
		}
		rl, err := x509.ParseRevocationList(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse CRL PEM: %w", err)
		}
		crls = append(crls, rl)
	}
	if len(crls) > 0 {
		return crls, nil
	}
	rl, err := x509.ParseRevocationList(bytes.TrimSpace(data))
	if err != nil {
		return nil, errors.New("no PEM or DER CRL found")
	}
	return []*x509.RevocationList{rl}, nil
}

func verifyCRL(rl *x509.RevocationList, caCerts []*x509.Certificate, now time.Time) (*x509.Certificate, error) {
	var signer *x509.Certificate
	issuerMatched := false
	for _, ca := range caCerts {
		if !bytes.Equal(rl.RawIssuer, ca.RawSubject) {
			continue
		}
		issuerMatched = true
		if err := rl.CheckSignatureFrom(ca); err == nil {
			signer = ca
			break
		}
	}
	if signer == nil {
		if issuerMatched {
			return nil, fmt.Errorf("CRL signature not valid for issuer %q", rl.Issuer.CommonName)
		}
		return nil, fmt.Errorf("CRL issuer %q is not the configured client CA", rl.Issuer.CommonName)
	}
	if rl.NextUpdate.IsZero() {
		return nil, errors.New("CRL nextUpdate is missing")
	}
	if now.Before(rl.ThisUpdate) {
		return nil, fmt.Errorf("CRL is not yet valid (thisUpdate=%s)", rl.ThisUpdate.UTC().Format(time.RFC3339))
	}
	if !now.Before(rl.NextUpdate) {
		return nil, fmt.Errorf("CRL expired at %s", rl.NextUpdate.UTC().Format(time.RFC3339))
	}
	return signer, nil
}

// checkClientCert 校验客户端叶证书未被当前 CRL 吊销，且其签发 CA 被 CRL
// 覆盖、CRL 仍在有效期内；未覆盖、过期或被吊销均 fail-closed。
func checkClientCert(leaf, issuer *x509.Certificate, crls map[string]*x509.RevocationList, now time.Time) error {
	if leaf == nil || issuer == nil {
		return errors.New("client certificate issuer is not covered by CRL")
	}
	rl, ok := crls[crlKey(issuer)]
	if !ok {
		return fmt.Errorf("client certificate issuer %q is not covered by CRL", leaf.Issuer.CommonName)
	}
	if rl.NextUpdate.IsZero() || now.Before(rl.ThisUpdate) || !now.Before(rl.NextUpdate) {
		return fmt.Errorf("CRL for issuer %q is outside its validity window", leaf.Issuer.CommonName)
	}
	for _, entry := range rl.RevokedCertificateEntries {
		if entry.SerialNumber != nil && leaf.SerialNumber != nil && entry.SerialNumber.Cmp(leaf.SerialNumber) == 0 {
			return fmt.Errorf("client certificate serial %s is revoked", leaf.SerialNumber)
		}
	}
	return nil
}

// enforceCRL 在后续 HTTP 请求上按当前传输状态中的 CRL 再次校验客户端证书，
// 使 SIGHUP 轮换 CRL 能拒绝已建立 keep-alive 连接上的被吊销证书（W-23）。
func enforceCRL(next http.Handler, state *atomic.Pointer[transportState]) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := state.Load()
		if st != nil && len(st.crls) > 0 {
			ok := false
			if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 1 {
				chain := r.TLS.VerifiedChains[0]
				ok = checkClientCert(chain[0], chain[1], st.crls, time.Now()) == nil
			}
			if !ok {
				writeProblem(w, http.StatusForbidden, problemRevoked)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
