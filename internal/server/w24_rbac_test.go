package server

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/testutil"
)

type w24TLSFiles struct {
	ca         string
	serverCert string
	serverKey  string
	aliceCert  string
	aliceKey   string
	bobCert    string
	bobKey     string
	daveCert   string
	daveKey    string
}

func writeW24TLSFiles(t *testing.T, pki *testutil.TestPKI) w24TLSFiles {
	t.Helper()
	dir := t.TempDir()
	srvCert, srvKey, err := pki.IssueServer()
	if err != nil {
		t.Fatal(err)
	}
	aliceCert, aliceKey, err := pki.IssueClientSerial("alice", 101)
	if err != nil {
		t.Fatal(err)
	}
	bobCert, bobKey, err := pki.IssueClientSerial("bob", 102)
	if err != nil {
		t.Fatal(err)
	}
	daveCert, daveKey, err := pki.IssueClient("dave-cn", "ignored", "dave")
	if err != nil {
		t.Fatal(err)
	}
	f := w24TLSFiles{
		ca: filepath.Join(dir, "ca.pem"), serverCert: filepath.Join(dir, "server.crt"),
		serverKey: filepath.Join(dir, "server.key"),
		aliceCert: filepath.Join(dir, "alice.crt"), aliceKey: filepath.Join(dir, "alice.key"),
		bobCert: filepath.Join(dir, "bob.crt"), bobKey: filepath.Join(dir, "bob.key"),
		daveCert: filepath.Join(dir, "dave.crt"), daveKey: filepath.Join(dir, "dave.key"),
	}
	for path, data := range map[string][]byte{
		f.ca: pki.CAPEM(), f.serverCert: srvCert, f.serverKey: srvKey,
		f.aliceCert: aliceCert, f.aliceKey: aliceKey,
		f.bobCert: bobCert, f.bobKey: bobKey,
		f.daveCert: daveCert, f.daveKey: daveKey,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func w24RBAC() []config.RBACRule {
	return []config.RBACRule{
		{Client: "alice", Methods: []string{"GET", "HEAD"}, Paths: []string{"/v1/state", "/v1/links", "/v1/policies/*", "/metrics"}},
		{Client: "bob", Methods: []string{"GET", "POST", "PUT"}, Paths: []string{"/v1/policies", "/v1/policies/*"}},
		{Client: "dave", Methods: []string{"*"}, Paths: []string{"*"}},
	}
}

func w24Config(files w24TLSFiles, rules []config.RBACRule) config.Config {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCertFile = files.serverCert
	cfg.TLSKeyFile = files.serverKey
	cfg.TLSClientCAFile = files.ca
	cfg.TLSAllowedClients = []string{"alice", "bob", "dave"}
	cfg.TLSRBAC = rules
	return cfg
}

func w24Do(addr, caFile, certFile, keyFile, bearer, method, path string) (int, string, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return 0, "", err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return 0, "", os.ErrInvalid
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return 0, "", err
	}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{pair},
			ServerName:   "localhost",
			MinVersion:   tls.VersionTLS12,
		},
		DisableKeepAlives: true,
	}}
	req, err := http.NewRequest(method, "https://"+addr+path, nil)
	if err != nil {
		return 0, "", err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(body), nil
}

func TestListenMTLSRBACPathAndMethod(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW24TLSFiles(t, pki)
	cfg := w24Config(files, w24RBAC())
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate RBAC config: %v", err)
	}
	var hits atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r.Method + " " + r.URL.Path))
	})
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	addr := ln.Addr().String()

	creds := map[string][2]string{
		"alice": {files.aliceCert, files.aliceKey},
		"bob":   {files.bobCert, files.bobKey},
		"dave":  {files.daveCert, files.daveKey},
	}
	cases := []struct {
		client, method, path string
		wantStatus           int
		wantBody             string
	}{
		{"alice", "GET", "/v1/state", 200, "GET /v1/state"},
		{"alice", "HEAD", "/v1/state", 200, ""},
		{"alice", "GET", "/v1/links", 200, "GET /v1/links"},
		{"alice", "GET", "/v1/policies/home", 200, "GET /v1/policies/home"},
		{"alice", "GET", "/metrics", 200, "GET /metrics"},
		{"alice", "GET", "/v1/policies", 403, "auth.rbac_forbidden"},
		{"alice", "POST", "/v1/policies", 403, "auth.rbac_forbidden"},
		{"alice", "GET", "/v1/db/backup", 403, "auth.rbac_forbidden"},
		{"bob", "GET", "/v1/policies", 200, "GET /v1/policies"},
		{"bob", "POST", "/v1/policies", 200, "POST /v1/policies"},
		{"bob", "PUT", "/v1/policies/home", 200, "PUT /v1/policies/home"},
		{"bob", "GET", "/v1/policies/home/revisions", 200, "GET /v1/policies/home/revisions"},
		{"bob", "DELETE", "/v1/policies/home", 403, "auth.rbac_forbidden"},
		{"bob", "GET", "/v1/state", 403, "auth.rbac_forbidden"},
		{"dave", "DELETE", "/v1/db/backup", 200, "DELETE /v1/db/backup"},
		{"dave", "GET", "/", 200, "GET /"},
	}
	allowedHits := int64(0)
	for _, tc := range cases {
		cred := creds[tc.client]
		status, body, err := w24Do(addr, files.ca, cred[0], cred[1], "", tc.method, tc.path)
		if err != nil {
			t.Fatalf("%s %s %s: %v", tc.client, tc.method, tc.path, err)
		}
		if status != tc.wantStatus || (tc.wantBody != "" && !strings.Contains(body, tc.wantBody)) {
			t.Errorf("%s %s %s = %d %q, want %d contains %q", tc.client, tc.method, tc.path, status, body, tc.wantStatus, tc.wantBody)
		}
		if tc.wantStatus == 200 {
			allowedHits++
		}
	}
	if hits.Load() != allowedHits {
		t.Fatalf("handler hits = %d, want %d (denied requests must not reach handler)", hits.Load(), allowedHits)
	}
}

func TestListenMTLSWithoutRBACAllowsAll(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW24TLSFiles(t, pki)
	cfg := w24Config(files, nil)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	addr := ln.Addr().String()
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/db/backup"}, {"DELETE", "/anything"}, {"GET", "/v1/state"},
	} {
		status, body, err := w24Do(addr, files.ca, files.aliceCert, files.aliceKey, "", tc.method, tc.path)
		if err != nil || status != http.StatusOK {
			t.Fatalf("%s %s without RBAC = %d %q err=%v", tc.method, tc.path, status, body, err)
		}
	}
}

func TestListenMTLSRBACWithBearerAndCRL(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW24TLSFiles(t, pki)
	dir := t.TempDir()
	crlPath := filepath.Join(dir, "clients.crl")
	now := time.Now()
	// Valid CRL covering the client CA without revoking test clients; CRL
	// request-level revocation on existing connections is covered by W-23.
	crlPEM, err := pki.IssueCRL([]*big.Int{big.NewInt(999)}, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(crlPath, crlPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := w24Config(files, w24RBAC())
	cfg.AuthToken = "secret"
	cfg.TLSCRLFile = crlPath
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen RBAC+bearer+CRL: %v", err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	addr := ln.Addr().String()

	cases := []struct {
		name, client, bearer, method, path string
		wantStatus                         int
		wantBody                           string
	}{
		{"missing bearer first", "dave", "", "GET", "/v1/state", 401, "server.unauthorized"},
		{"bearer allows admin", "dave", "secret", "GET", "/v1/state", 200, ""},
		{"bearer but RBAC denies path", "bob", "secret", "POST", "/v1/state", 403, "auth.rbac_forbidden"},
		{"CRL active and RBAC allows", "alice", "secret", "GET", "/v1/state", 200, ""},
		{"allowed bob", "bob", "secret", "PUT", "/v1/policies/home", 200, ""},
	}
	creds := map[string][2]string{
		"alice": {files.aliceCert, files.aliceKey},
		"bob":   {files.bobCert, files.bobKey},
		"dave":  {files.daveCert, files.daveKey},
	}
	for _, tc := range cases {
		cred := creds[tc.client]
		status, body, err := w24Do(addr, files.ca, cred[0], cred[1], tc.bearer, tc.method, tc.path)
		if err != nil {
			t.Fatalf("%s: TLS/HTTP error: %v", tc.name, err)
		}
		if status != tc.wantStatus || (tc.wantBody != "" && !strings.Contains(body, tc.wantBody)) {
			t.Errorf("%s = %d %q, want %d contains %q", tc.name, status, body, tc.wantStatus, tc.wantBody)
		}
	}
}

func TestReloadRBACAppliesToExistingConnection(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW24TLSFiles(t, pki)
	cfg := w24Config(files, w24RBAC())
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	tr, err := ListenReloadable(cfg, h)
	if err != nil {
		t.Fatalf("ListenReloadable: %v", err)
	}
	addr, _ := startW23TLS(t, tr)

	caPEM, err := os.ReadFile(files.ca)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("bad test CA")
	}
	pair, err := tls.LoadX509KeyPair(files.aliceCert, files.aliceKey)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{pair},
		ServerName: "localhost", MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	do := func(method, path string) (int, string) {
		t.Helper()
		if _, err := io.WriteString(conn, method+" "+path+" HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatalf("write request: %v", err)
		}
		resp, err := http.ReadResponse(br, &http.Request{Method: method})
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.StatusCode, string(body)
	}
	if status, body := do("GET", "/v1/state"); status != 200 {
		t.Fatalf("initial GET /v1/state = %d %s", status, body)
	}
	if status, body := do("GET", "/v1/links"); status != 200 {
		t.Fatalf("initial GET /v1/links = %d %s", status, body)
	}

	// Revoke /v1/state from alice by hot reload; the same keep-alive connection
	// must be denied on its next request, while /v1/links remains allowed.
	narrowed := cfg
	narrowed.TLSRBAC = append([]config.RBACRule(nil), cfg.TLSRBAC...)
	narrowed.TLSRBAC[0] = config.RBACRule{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/links"}}
	if err := narrowed.Validate(); err != nil {
		t.Fatalf("narrowed validate: %v", err)
	}
	if err := tr.Reload(narrowed); err != nil {
		t.Fatalf("reload narrowed RBAC: %v", err)
	}
	if status, body := do("GET", "/v1/state"); status != 403 || !strings.Contains(body, "auth.rbac_forbidden") {
		t.Fatalf("GET /v1/state after narrowing = %d %s", status, body)
	}
	if status, body := do("GET", "/v1/links"); status != 200 {
		t.Fatalf("GET /v1/links after narrowing = %d %s", status, body)
	}

	// Invalid rules make Reload fail without changing active rules.
	broken := narrowed
	broken.TLSRBAC = append([]config.RBACRule(nil), narrowed.TLSRBAC...)
	broken.TLSRBAC[0].Methods = nil
	if err := tr.Reload(broken); err == nil || !strings.Contains(err.Error(), "methods must not be empty") {
		t.Fatalf("invalid RBAC reload err = %v", err)
	}
	if status, body := do("GET", "/v1/links"); status != 200 {
		t.Fatalf("old RBAC not preserved after failed reload = %d %s", status, body)
	}

	// Removing tls_rbac restores the W-18 global ACL admin behavior.
	cleared := narrowed
	cleared.TLSRBAC = nil
	if err := tr.Reload(cleared); err != nil {
		t.Fatalf("reload cleared RBAC: %v", err)
	}
	if status, body := do("POST", "/v1/state"); status != 200 {
		t.Fatalf("POST /v1/state after clearing RBAC = %d %s", status, body)
	}
}

func TestEnforceRBACDirectEdgeCases(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	aliceCertPEM, _, err := pki.IssueClientSerial("alice", 201)
	if err != nil {
		t.Fatal(err)
	}
	bobCertPEM, _, err := pki.IssueClientSerial("bob", 202)
	if err != nil {
		t.Fatal(err)
	}
	parse := func(data []byte) *x509.Certificate {
		block, _ := pem.Decode(data)
		if block == nil {
			t.Fatal("no cert PEM")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	alice, bob := parse(aliceCertPEM), parse(bobCertPEM)
	rbac, err := config.CompileTLSRBAC([]config.RBACRule{
		{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}},
	}, []string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	state := &atomic.Pointer[transportState]{}
	state.Store(&transportState{
		allowed: map[string]struct{}{"alice": {}},
		rbac:    rbac,
	})
	called := 0
	h := enforceRBAC(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}), state)

	newReq := func(method, target string, cert *x509.Certificate) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		if cert != nil {
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
		}
		return r
	}
	cases := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"allowed", newReq("GET", "/v1/state", alice), 200},
		{"cleaned path allowed", newReq("GET", "/v1/policies/../state", alice), 200},
		{"traversal denied", newReq("GET", "/v1/state/../db/backup", alice), 403},
		{"wrong method", newReq("POST", "/v1/state", alice), 403},
		{"unknown identity", newReq("GET", "/v1/state", bob), 403},
		{"missing tls", newReq("GET", "/v1/state", nil), 403},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, tc.req)
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d want %d body=%s", tc.name, rec.Code, tc.want, rec.Body)
		}
		if tc.want == 403 && !strings.Contains(rec.Body.String(), "auth.rbac_forbidden") {
			t.Errorf("%s: body = %s", tc.name, rec.Body)
		}
	}
	if called != 2 {
		t.Fatalf("handler called %d times, want 2", called)
	}

	noRules := &atomic.Pointer[transportState]{}
	noRules.Store(&transportState{})
	called = 0
	open := enforceRBAC(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}), noRules)
	rec := httptest.NewRecorder()
	open.ServeHTTP(rec, newReq("DELETE", "/anything", nil))
	if rec.Code != http.StatusOK || called != 1 {
		t.Fatalf("no RBAC state = %d called=%d", rec.Code, called)
	}
}

func TestListenReloadableRejectsTLSRBACWithoutMTLS(t *testing.T) {
	cfg := config.Default()
	cfg.Socket = filepath.Join(t.TempDir(), "control.sock")
	cfg.TLSRBAC = []config.RBACRule{{
		Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"},
	}}
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	if _, err := ListenReloadable(cfg, h); err == nil || !strings.Contains(err.Error(), "tls_rbac requires mTLS") {
		t.Fatalf("local tls_rbac ListenReloadable err = %v", err)
	}
	plain := config.Default()
	plain.Listen = "127.0.0.1:0"
	plain.AuthToken = "token"
	tr, err := ListenReloadable(plain, h)
	if err != nil {
		t.Fatalf("plain ListenReloadable: %v", err)
	}
	t.Cleanup(func() { _ = tr.Listener().Close() })
	bad := plain
	bad.TLSRBAC = cfg.TLSRBAC
	if err := tr.Reload(bad); err == nil || !strings.Contains(err.Error(), "tls_rbac requires mTLS") {
		t.Fatalf("plain Reload with tls_rbac err = %v", err)
	}
}
