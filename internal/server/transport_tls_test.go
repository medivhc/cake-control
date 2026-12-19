package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/testutil"
)

type testTLSFiles struct {
	ca         string
	serverCert string
	serverKey  string
	clientCert string
	clientKey  string
}

func writeTestTLSFiles(t *testing.T, pki *testutil.TestPKI, cn string, dns ...string) testTLSFiles {
	t.Helper()
	dir := t.TempDir()
	srvCert, srvKey, err := pki.IssueServer()
	if err != nil {
		t.Fatal(err)
	}
	cliCert, cliKey, err := pki.IssueClient(cn, dns...)
	if err != nil {
		t.Fatal(err)
	}
	f := testTLSFiles{
		ca:         filepath.Join(dir, "ca.pem"),
		serverCert: filepath.Join(dir, "server.crt"),
		serverKey:  filepath.Join(dir, "server.key"),
		clientCert: filepath.Join(dir, "client.crt"),
		clientKey:  filepath.Join(dir, "client.key"),
	}
	for path, data := range map[string][]byte{
		f.ca: pki.CAPEM(), f.serverCert: srvCert, f.serverKey: srvKey,
		f.clientCert: cliCert, f.clientKey: cliKey,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func httpsGet(addr string, caFile, certFile, keyFile, bearer string) (int, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return 0, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return 0, io.ErrUnexpectedEOF
	}
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return 0, err
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	req, err := http.NewRequest(http.MethodGet, "https://"+addr+"/v1/state", nil)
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

func TestListenRemoteMTLSAndACL(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	allowed := writeTestTLSFiles(t, pki, "allowed-client")
	dnsAllowed := writeTestTLSFiles(t, pki, "dns-other", "dns-allowed")
	denied := writeTestTLSFiles(t, pki, "intruder")
	otherCA, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	wrongCA := writeTestTLSFiles(t, otherCA, "allowed-client")

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCertFile = allowed.serverCert
	cfg.TLSKeyFile = allowed.serverKey
	cfg.TLSClientCAFile = allowed.ca
	cfg.TLSAllowedClients = []string{"allowed-client", "dns-allowed"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("mTLS config validate: %v", err)
	}
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen mTLS: %v", err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	addr := ln.Addr().String()

	if status, err := httpsGet(addr, allowed.ca, allowed.clientCert, allowed.clientKey, ""); err != nil || status != http.StatusOK {
		t.Fatalf("allowed CN client = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr, allowed.ca, dnsAllowed.clientCert, dnsAllowed.clientKey, ""); err != nil || status != http.StatusOK {
		t.Fatalf("allowed DNS SAN client = %d err=%v", status, err)
	}
	for name, tc := range map[string]struct{ ca, cert, key string }{
		"denied CN": {allowed.ca, denied.clientCert, denied.clientKey},
		"no client": {allowed.ca, "", ""},
		"wrong CA":  {allowed.ca, wrongCA.clientCert, wrongCA.clientKey},
	} {
		if status, err := httpsGet(addr, tc.ca, tc.cert, tc.key, ""); err == nil {
			t.Fatalf("%s: expected TLS rejection, got status %d", name, status)
		}
	}

	// mTLS + optional bearer token：证书通过后仍要求 Bearer。
	cfg.AuthToken = "secret"
	ln2, wrapped2, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen mTLS+bearer: %v", err)
	}
	srv2 := &http.Server{Handler: wrapped2}
	go func() { _ = srv2.Serve(ln2) }()
	t.Cleanup(func() {
		_ = srv2.Close()
		_ = ln2.Close()
	})
	addr2 := ln2.Addr().String()
	if status, err := httpsGet(addr2, allowed.ca, allowed.clientCert, allowed.clientKey, ""); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("mTLS without bearer = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr2, allowed.ca, allowed.clientCert, allowed.clientKey, "secret"); err != nil || status != http.StatusOK {
		t.Fatalf("mTLS with bearer = %d err=%v", status, err)
	}
}

func TestListenTLSRejectsInvalidConfig(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeTestTLSFiles(t, pki, "allowed-client")
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	base := config.Default()
	base.Listen = "127.0.0.1:0"
	base.TLSCertFile = files.serverCert
	base.TLSKeyFile = files.serverKey
	base.TLSClientCAFile = files.ca
	base.TLSAllowedClients = []string{"allowed-client"}

	cases := []struct {
		name string
		mut  func(*config.Config)
		want string
	}{
		{"missing cert file", func(c *config.Config) { c.TLSCertFile = "/nonexistent/server.crt" }, "cert/key"},
		{"missing key file", func(c *config.Config) { c.TLSKeyFile = "/nonexistent/server.key" }, "cert/key"},
		{"missing ca", func(c *config.Config) { c.TLSClientCAFile = "/nonexistent/ca.crt" }, "client CA"},
		{"partial tls", func(c *config.Config) { c.TLSKeyFile = "" }, "tls_key_file"},
		{"empty allowed", func(c *config.Config) { c.TLSAllowedClients = nil }, "tls_allowed_clients"},
		{"blank allowed", func(c *config.Config) { c.TLSAllowedClients = []string{" "} }, "tls_allowed_clients"},
		{"tls without listen", func(c *config.Config) { c.Listen = "" }, "require listen"},
	}
	for _, tc := range cases {
		cfg := base
		cfg.TLSAllowedClients = append([]string(nil), base.TLSAllowedClients...)
		tc.mut(&cfg)
		if _, _, err := Listen(cfg, h); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want contains %q", tc.name, err, tc.want)
		}
	}
	// Invalid CA PEM must be rejected.
	dir := t.TempDir()
	badCA := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := base
	cfg.TLSClientCAFile = badCA
	if _, _, err := Listen(cfg, h); err == nil || !strings.Contains(err.Error(), "no PEM certificates") {
		t.Fatalf("bad CA err = %v", err)
	}
	if _, _, err := Listen(base, nil); err == nil {
		t.Fatal("nil handler must be rejected")
	}
}
