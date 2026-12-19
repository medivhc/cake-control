package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/testutil"
)

func startReloadableServer(t *testing.T, tr *ReloadableTransport) string {
	t.Helper()
	srv := &http.Server{Handler: tr.Handler()}
	go func() { _ = srv.Serve(tr.Listener()) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = tr.Listener().Close()
	})
	return tr.Listener().Addr().String()
}

func plainGetStatus(addr, bearer string) (int, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/state", nil)
	if err != nil {
		return 0, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func TestReloadableTransportRotatesBearerToken(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.AuthToken = "token-one"
	tr, err := ListenReloadable(cfg, h)
	if err != nil {
		t.Fatalf("ListenReloadable: %v", err)
	}
	addr := startReloadableServer(t, tr)

	if status, err := plainGetStatus(addr, "token-one"); err != nil || status != http.StatusOK {
		t.Fatalf("initial token = %d err=%v", status, err)
	}
	if status, err := plainGetStatus(addr, "wrong"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d err=%v", status, err)
	}

	rotated := cfg
	rotated.AuthToken = "token-two"
	if err := tr.Reload(rotated); err != nil {
		t.Fatalf("Reload token: %v", err)
	}
	if status, err := plainGetStatus(addr, "token-one"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("old token after reload = %d err=%v", status, err)
	}
	if status, err := plainGetStatus(addr, "token-two"); err != nil || status != http.StatusOK {
		t.Fatalf("new token after reload = %d err=%v", status, err)
	}

	// 失败的重载不得改变生效凭证。
	badToken := cfg
	badToken.AuthToken = " "
	if err := tr.Reload(badToken); err == nil || !strings.Contains(err.Error(), "auth_token") {
		t.Fatalf("empty token reload err = %v", err)
	}
	if status, err := plainGetStatus(addr, "token-two"); err != nil || status != http.StatusOK {
		t.Fatalf("token changed after rejected reload = %d err=%v", status, err)
	}

	changedListen := rotated
	changedListen.Listen = "127.0.0.1:1"
	if err := tr.Reload(changedListen); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("listen change reload err = %v", err)
	}
	switched := config.Default()
	switched.Socket = filepath.Join(t.TempDir(), "control.sock")
	if err := tr.Reload(switched); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("mode switch reload err = %v", err)
	}
	var nilTransport *ReloadableTransport
	if err := nilTransport.Reload(rotated); err == nil {
		t.Fatal("nil transport reload must fail")
	}
}

func dialPeerLeafDER(addr, caFile, certFile, keyFile string) ([]byte, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, io.ErrUnexpectedEOF
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return state.PeerCertificates[0].Raw, nil
}

func writeClientFiles(t *testing.T, pki *testutil.TestPKI, cn string) (ca, cert, key string) {
	t.Helper()
	files := writeTestTLSFiles(t, pki, cn)
	return files.ca, files.clientCert, files.clientKey
}

func TestReloadableTransportRotatesTLSAndACL(t *testing.T) {
	pki1, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	pki2, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	alice1 := writeTestTLSFiles(t, pki1, "alice")
	aliceCA, aliceCert, aliceKey := writeClientFiles(t, pki1, "alice")
	bob1CA, bob1Cert, bob1Key := writeClientFiles(t, pki1, "bob")
	carol2 := writeTestTLSFiles(t, pki2, "carol")
	carolCA, carolCert, carolKey := writeClientFiles(t, pki2, "carol")
	daveCA, daveCert, daveKey := writeClientFiles(t, pki2, "dave")

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCertFile = alice1.serverCert
	cfg.TLSKeyFile = alice1.serverKey
	cfg.TLSClientCAFile = alice1.ca
	cfg.TLSAllowedClients = []string{"alice"}
	cfg.AuthToken = "bear-one"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config validate: %v", err)
	}
	tr, err := ListenReloadable(cfg, h)
	if err != nil {
		t.Fatalf("ListenReloadable mTLS: %v", err)
	}
	addr := startReloadableServer(t, tr)

	if status, err := httpsGet(addr, aliceCA, aliceCert, aliceKey, "bear-one"); err != nil || status != http.StatusOK {
		t.Fatalf("alice initial = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr, aliceCA, aliceCert, aliceKey, ""); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("alice missing bearer = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr, bob1CA, bob1Cert, bob1Key, "bear-one"); err == nil {
		t.Fatalf("bob should be denied by ACL, got %d", status)
	}

	// 原子轮换客户端 CA、服务端证书、ACL 与 Bearer。
	rotated := cfg
	rotated.TLSCertFile = carol2.serverCert
	rotated.TLSKeyFile = carol2.serverKey
	rotated.TLSClientCAFile = carol2.ca
	rotated.TLSAllowedClients = []string{"carol"}
	rotated.AuthToken = "bear-two"
	if err := tr.Reload(rotated); err != nil {
		t.Fatalf("Reload mTLS bundle: %v", err)
	}
	if status, err := httpsGet(addr, aliceCA, aliceCert, aliceKey, "bear-two"); err == nil {
		t.Fatalf("old CA client should be rejected after CA rotation, got %d", status)
	}
	if status, err := httpsGet(addr, carolCA, carolCert, carolKey, "bear-one"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("new client old bearer = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr, carolCA, carolCert, carolKey, "bear-two"); err != nil || status != http.StatusOK {
		t.Fatalf("new client new bearer = %d err=%v", status, err)
	}

	// 仅轮换服务端证书（同一 CA/ACL），新握手应拿到新叶证书。
	beforeLeaf, err := dialPeerLeafDER(addr, carolCA, carolCert, carolKey)
	if err != nil {
		t.Fatalf("dial before cert rotation: %v", err)
	}
	certRotated := rotated
	daveFiles := writeTestTLSFiles(t, pki2, "dave")
	certRotated.TLSCertFile = daveFiles.serverCert
	certRotated.TLSKeyFile = daveFiles.serverKey
	if err := tr.Reload(certRotated); err != nil {
		t.Fatalf("Reload server cert: %v", err)
	}
	afterLeaf, err := dialPeerLeafDER(addr, carolCA, carolCert, carolKey)
	if err != nil {
		t.Fatalf("dial after cert rotation: %v", err)
	}
	if string(beforeLeaf) == string(afterLeaf) {
		t.Fatal("server certificate did not rotate on reload")
	}

	// 仅轮换 ACL：carol 被移除，dave 被允许；Bearer 不变。
	aclRotated := certRotated
	aclRotated.TLSAllowedClients = []string{"dave"}
	if err := tr.Reload(aclRotated); err != nil {
		t.Fatalf("Reload ACL: %v", err)
	}
	if status, err := httpsGet(addr, carolCA, carolCert, carolKey, "bear-two"); err == nil {
		t.Fatalf("carol should be denied after ACL rotation, got %d", status)
	}
	if status, err := httpsGet(addr, daveCA, daveCert, daveKey, "bear-two"); err != nil || status != http.StatusOK {
		t.Fatalf("dave after ACL rotation = %d err=%v", status, err)
	}

	// 无效证书/空 ACL 的重载失败必须保持上一份生效配置。
	badCert := aclRotated
	badCert.TLSCertFile = "/nonexistent/server.crt"
	if err := tr.Reload(badCert); err == nil || !strings.Contains(err.Error(), "cert/key") {
		t.Fatalf("invalid cert reload err = %v", err)
	}
	badACL := aclRotated
	badACL.TLSAllowedClients = nil
	if err := tr.Reload(badACL); err == nil || !strings.Contains(err.Error(), "tls_allowed_clients") {
		t.Fatalf("empty ACL reload err = %v", err)
	}
	badCA := aclRotated
	badCA.TLSClientCAFile = filepath.Join(t.TempDir(), "missing-ca.pem")
	if err := tr.Reload(badCA); err == nil || !strings.Contains(err.Error(), "client CA") {
		t.Fatalf("missing CA reload err = %v", err)
	}
	if status, err := httpsGet(addr, daveCA, daveCert, daveKey, "bear-two"); err != nil || status != http.StatusOK {
		t.Fatalf("active credentials changed after rejected reloads = %d err=%v", status, err)
	}
}
