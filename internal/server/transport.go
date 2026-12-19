package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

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
	if handler == nil {
		return nil, nil, errors.New("server: nil handler")
	}
	if strings.TrimSpace(cfg.Listen) != "" {
		if cfg.TLSConfigured() {
			tlsCfg, err := serverTLSConfig(cfg)
			if err != nil {
				return nil, nil, err
			}
			raw, err := net.Listen("tcp", cfg.Listen)
			if err != nil {
				return nil, nil, fmt.Errorf("server: listen tcp %s: %w", cfg.Listen, err)
			}
			wrapped := handler
			if strings.TrimSpace(cfg.AuthToken) != "" {
				wrapped = RequireBearer(wrapped, cfg.AuthToken)
			}
			return tls.NewListener(raw, tlsCfg), wrapped, nil
		}
		if strings.TrimSpace(cfg.AuthToken) == "" {
			return nil, nil, errors.New("server: TCP listen requires auth_token")
		}
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, nil, fmt.Errorf("server: listen tcp %s: %w", cfg.Listen, err)
		}
		return ln, RequireBearer(handler, cfg.AuthToken), nil
	}
	if cfg.TLSConfigured() {
		return nil, nil, errors.New("server: TLS settings require listen")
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
