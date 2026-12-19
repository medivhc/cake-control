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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/testutil"
)

type w23TLSFiles struct {
	ca         string
	serverCert string
	serverKey  string
	aliceCert  string
	aliceKey   string
	bobCert    string
	bobKey     string
}

func writeW23TLSFiles(t *testing.T, pki *testutil.TestPKI, aliceSerial, bobSerial int64) w23TLSFiles {
	t.Helper()
	dir := t.TempDir()
	srvCert, srvKey, err := pki.IssueServer()
	if err != nil {
		t.Fatal(err)
	}
	aliceCert, aliceKey, err := pki.IssueClientSerial("alice", aliceSerial)
	if err != nil {
		t.Fatal(err)
	}
	bobCert, bobKey, err := pki.IssueClientSerial("bob", bobSerial)
	if err != nil {
		t.Fatal(err)
	}
	f := w23TLSFiles{
		ca:         filepath.Join(dir, "ca.pem"),
		serverCert: filepath.Join(dir, "server.crt"),
		serverKey:  filepath.Join(dir, "server.key"),
		aliceCert:  filepath.Join(dir, "alice.crt"),
		aliceKey:   filepath.Join(dir, "alice.key"),
		bobCert:    filepath.Join(dir, "bob.crt"),
		bobKey:     filepath.Join(dir, "bob.key"),
	}
	for path, data := range map[string][]byte{
		f.ca: pki.CAPEM(), f.serverCert: srvCert, f.serverKey: srvKey,
		f.aliceCert: aliceCert, f.aliceKey: aliceKey, f.bobCert: bobCert, f.bobKey: bobKey,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func writeW23CRL(t *testing.T, pki *testutil.TestPKI, path string, serials []int64, der bool) {
	t.Helper()
	revoked := make([]*big.Int, 0, len(serials))
	for _, s := range serials {
		revoked = append(revoked, big.NewInt(s))
	}
	now := time.Now()
	pemCRL, err := pki.IssueCRL(revoked, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	data := pemCRL
	if der {
		block, _ := pem.Decode(pemCRL)
		if block == nil {
			t.Fatal("testutil IssueCRL returned no PEM block")
		}
		data = block.Bytes
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func w23MTLSConfig(f w23TLSFiles, crlPath string, allowed ...string) config.Config {
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCertFile = f.serverCert
	cfg.TLSKeyFile = f.serverKey
	cfg.TLSClientCAFile = f.ca
	cfg.TLSCRLFile = crlPath
	cfg.TLSAllowedClients = allowed
	return cfg
}

func startW23TLS(t *testing.T, tr *ReloadableTransport) (string, *http.Server) {
	t.Helper()
	srv := &http.Server{Handler: tr.Handler()}
	go func() { _ = srv.Serve(tr.Listener()) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = tr.Listener().Close()
	})
	return tr.Listener().Addr().String(), srv
}

func TestListenMTLSWithCRLRevocation(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW23TLSFiles(t, pki, 10, 11)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	for _, tc := range []struct {
		name string
		der  bool
	}{
		{"pem-crl", false},
		{"der-crl", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crlPath := filepath.Join(t.TempDir(), "clients.crl")
			writeW23CRL(t, pki, crlPath, []int64{10}, tc.der)
			cfg := w23MTLSConfig(files, crlPath, "alice", "bob")
			if err := cfg.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
			ln, wrapped, err := Listen(cfg, h)
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			srv := &http.Server{Handler: wrapped}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
			addr := ln.Addr().String()

			if status, err := httpsGet(addr, files.ca, files.aliceCert, files.aliceKey, ""); err == nil {
				t.Fatalf("revoked alice accepted with status %d", status)
			}
			if status, err := httpsGet(addr, files.ca, files.bobCert, files.bobKey, ""); err != nil || status != http.StatusOK {
				t.Fatalf("unrevoked bob = %d err=%v", status, err)
			}
		})
	}
}

func TestListenMTLSWithCRLRejectsUncoveredIssuer(t *testing.T) {
	pki1, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	pki2, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW23TLSFiles(t, pki1, 10, 11)
	otherCert, otherKey, err := pki2.IssueClientSerial("carol", 12)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	otherCertPath := filepath.Join(dir, "carol.crt")
	otherKeyPath := filepath.Join(dir, "carol.key")
	if err := os.WriteFile(otherCertPath, otherCert, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherKeyPath, otherKey, 0o600); err != nil {
		t.Fatal(err)
	}
	multiCA := append(append([]byte(nil), pki1.CAPEM()...), pki2.CAPEM()...)
	caPath := filepath.Join(dir, "multi-ca.pem")
	if err := os.WriteFile(caPath, multiCA, 0o600); err != nil {
		t.Fatal(err)
	}
	files.ca = caPath
	crlPath := filepath.Join(dir, "pki1.crl")
	writeW23CRL(t, pki1, crlPath, nil, false)
	cfg := w23MTLSConfig(files, crlPath, "alice", "carol")
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	addr := ln.Addr().String()

	if status, err := httpsGet(addr, files.ca, files.aliceCert, files.aliceKey, ""); err != nil || status != http.StatusOK {
		t.Fatalf("covered alice = %d err=%v", status, err)
	}
	if status, err := httpsGet(addr, files.ca, otherCertPath, otherKeyPath, ""); err == nil {
		t.Fatalf("uncovered issuer carol accepted with status %d", status)
	}
}

func TestListenTLSRejectsInvalidCRL(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW23TLSFiles(t, pki, 10, 11)
	dir := t.TempDir()
	now := time.Now()
	validCRL := filepath.Join(dir, "valid.crl")
	writeW23CRL(t, pki, validCRL, nil, false)
	writeFile := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	issue := func(r *testutil.TestPKI, thisUpdate, nextUpdate time.Time) string {
		data, err := r.IssueCRL(nil, thisUpdate, nextUpdate)
		if err != nil {
			t.Fatal(err)
		}
		return writeFile("gen-"+thisUpdate.String()+".crl", data)
	}
	expired := issue(pki, now.Add(-2*time.Hour), now.Add(-time.Hour))
	future := issue(pki, now.Add(time.Hour), now.Add(2*time.Hour))
	otherCA, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	otherCRL := issue(otherCA, now.Add(-time.Hour), now.Add(time.Hour))
	badPEM := writeFile("bad.crl", []byte("not a crl"))

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	cases := []struct {
		name string
		path string
		want string
	}{
		{"missing file", filepath.Join(dir, "missing.crl"), "tls_crl_file"},
		{"malformed", badPEM, "tls_crl_file"},
		{"expired", expired, "expired"},
		{"not yet valid", future, "not yet valid"},
		{"wrong CA signature", otherCRL, "signature"},
	}
	for _, tc := range cases {
		cfg := w23MTLSConfig(files, tc.path, "alice", "bob")
		if _, _, err := Listen(cfg, h); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want contains %q", tc.name, err, tc.want)
		}
	}
	// Sanity: valid CRL starts.
	cfg := w23MTLSConfig(files, validCRL, "alice", "bob")
	ln, _, err := Listen(cfg, h)
	if err != nil {
		t.Fatalf("valid CRL rejected: %v", err)
	}
	_ = ln.Close()
}

func TestReloadCRLRevokesExistingConnection(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeW23TLSFiles(t, pki, 20, 21)
	crlPath := filepath.Join(t.TempDir(), "clients.crl")
	writeW23CRL(t, pki, crlPath, nil, false)
	cfg := w23MTLSConfig(files, crlPath, "alice", "bob")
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
	clientPair, err := tls.LoadX509KeyPair(files.aliceCert, files.aliceKey)
	if err != nil {
		t.Fatal(err)
	}
	dial := func() (*tls.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{clientPair},
			ServerName:   "localhost",
			MinVersion:   tls.VersionTLS12,
		})
	}
	conn, err := dial()
	if err != nil {
		t.Fatalf("dial before revocation: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	do := func() (int, string) {
		t.Helper()
		if _, err := io.WriteString(conn, "GET /v1/state HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatalf("write request: %v", err)
		}
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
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

	if status, body := do(); status != http.StatusOK {
		t.Fatalf("before revocation = %d %s", status, body)
	}

	// Revoke alice and reload: existing keep-alive connection is rejected on
	// its next request; new handshakes also fail.
	writeW23CRL(t, pki, crlPath, []int64{20}, false)
	if err := tr.Reload(cfg); err != nil {
		t.Fatalf("reload revoking CRL: %v", err)
	}
	if status, body := do(); status != http.StatusForbidden || !strings.Contains(body, "auth.client_revoked") {
		t.Fatalf("existing connection after revocation = %d %s", status, body)
	}
	if c, err := dial(); err == nil {
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, werr := io.WriteString(c, "GET /v1/state HTTP/1.1\r\nHost: localhost\r\n\r\n")
		if werr == nil {
			_, rerr := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodGet})
			if rerr == nil {
				_ = c.Close()
				t.Fatal("new connection for revoked alice was served")
			}
		}
		_ = c.Close()
	}
	if status, err := httpsGet(addr, files.ca, files.bobCert, files.bobKey, ""); err != nil || status != http.StatusOK {
		t.Fatalf("bob after alice revoked = %d err=%v", status, err)
	}

	// A new CRL that no longer lists alice lifts the per-request rejection.
	writeW23CRL(t, pki, crlPath, nil, false)
	if err := tr.Reload(cfg); err != nil {
		t.Fatalf("reload cleared CRL: %v", err)
	}
	if status, body := do(); status != http.StatusOK {
		t.Fatalf("existing connection after un-revoke = %d %s", status, body)
	}

	// Failed reload (malformed CRL) keeps the previous active CRL/state.
	writeW23CRL(t, pki, crlPath, []int64{20}, false)
	if err := tr.Reload(cfg); err != nil {
		t.Fatalf("reload re-revoking CRL: %v", err)
	}
	if err := os.WriteFile(crlPath, []byte("broken crl"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tr.Reload(cfg); err == nil || !strings.Contains(err.Error(), "tls_crl_file") {
		t.Fatalf("malformed reload err = %v", err)
	}
	if status, body := do(); status != http.StatusForbidden || !strings.Contains(body, "auth.client_revoked") {
		t.Fatalf("state changed after failed reload = %d %s", status, body)
	}
}

func TestCheckClientCertFreshnessAndCoverage(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	clientPEM, _, err := pki.IssueClientSerial("alice", 30)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(clientPEM)
	if block == nil {
		t.Fatal("no cert PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	crlPEM, err := pki.IssueCRL([]*big.Int{big.NewInt(30)}, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(crlPEM)
	rl, err := x509.ParseRevocationList(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caBlock, _ := pem.Decode(pki.CAPEM())
	if caBlock == nil {
		t.Fatal("no CA PEM")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	crls := map[string]*x509.RevocationList{crlKey(caCert): rl}

	if err := checkClientCert(leaf, caCert, crls, now); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revoked check err = %v", err)
	}
	if err := checkClientCert(leaf, caCert, crls, now.Add(2*time.Hour)); err == nil || !strings.Contains(err.Error(), "validity window") {
		t.Fatalf("expired check err = %v", err)
	}
	if err := checkClientCert(leaf, caCert, crls, now.Add(-2*time.Hour)); err == nil || !strings.Contains(err.Error(), "validity window") {
		t.Fatalf("not-yet-valid check err = %v", err)
	}
	if err := checkClientCert(leaf, caCert, map[string]*x509.RevocationList{}, now); err == nil || !strings.Contains(err.Error(), "not covered") {
		t.Fatalf("uncovered check err = %v", err)
	}
	if err := checkClientCert(leaf, nil, crls, now); err == nil || !strings.Contains(err.Error(), "not covered") {
		t.Fatalf("nil issuer check err = %v", err)
	}
	otherPKI, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	otherBlock, _ := pem.Decode(otherPKI.CAPEM())
	otherCA, err := x509.ParseCertificate(otherBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkClientCert(leaf, otherCA, crls, now); err == nil || !strings.Contains(err.Error(), "not covered") {
		t.Fatalf("same-subject other CA check err = %v", err)
	}
}
