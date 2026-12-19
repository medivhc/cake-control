package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/server"
	"github.com/medivhc/cake-control/internal/testutil"
)

type cliTLSFiles struct {
	ca, serverCert, serverKey, clientCert, clientKey string
}

func writeCLITLSFiles(t *testing.T, pki *testutil.TestPKI, cn string) cliTLSFiles {
	t.Helper()
	dir := t.TempDir()
	srvCert, srvKey, err := pki.IssueServer()
	if err != nil {
		t.Fatal(err)
	}
	cliCert, cliKey, err := pki.IssueClient(cn)
	if err != nil {
		t.Fatal(err)
	}
	f := cliTLSFiles{
		ca: filepath.Join(dir, "ca.pem"), serverCert: filepath.Join(dir, "server.crt"),
		serverKey: filepath.Join(dir, "server.key"), clientCert: filepath.Join(dir, "client.crt"),
		clientKey: filepath.Join(dir, "client.key"),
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

func startCLIMTLSServer(t *testing.T, files cliTLSFiles, allowed []string) string {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.TLSCertFile = files.serverCert
	cfg.TLSKeyFile = files.serverKey
	cfg.TLSClientCAFile = files.ca
	cfg.TLSAllowedClients = allowed
	if err := cfg.Validate(); err != nil {
		t.Fatalf("tls config: %v", err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/state" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"applied","source":"mtls"}`))
	})
	ln, wrapped, err := server.Listen(cfg, h)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srv := &http.Server{Handler: wrapped}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return "https://" + ln.Addr().String()
}

func TestHTTPSClientCertFlags(t *testing.T) {
	pki, err := testutil.NewTestPKI()
	if err != nil {
		t.Fatal(err)
	}
	files := writeCLITLSFiles(t, pki, "cakectl-test")
	baseURL := startCLIMTLSServer(t, files, []string{"cakectl-test"})

	var out, errOut bytes.Buffer
	code := runWithIO([]string{
		"state", "--server", baseURL, "--ca", files.ca,
		"--client-cert", files.clientCert, "--client-key", files.clientKey,
	}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"source":"mtls"`) {
		t.Fatalf("https state code=%d out=%s err=%s", code, out.String(), errOut.String())
	}

	// Without client certificate mTLS handshake fails (non-zero exit).
	out.Reset()
	errOut.Reset()
	code = runWithIO([]string{"state", "--server", baseURL, "--ca", files.ca}, &out, &errOut)
	if code == exitOK || !strings.Contains(errOut.String(), "cakectl:") {
		t.Fatalf("https without client cert code=%d out=%s err=%s", code, out.String(), errOut.String())
	}

	// TLS flags are rejected for plain http:// and local socket endpoints.
	for _, args := range [][]string{
		{"state", "--server", "http://127.0.0.1:1", "--ca", files.ca},
		{"state", "--socket", "/tmp/cake.sock", "--client-cert", files.clientCert, "--client-key", files.clientKey},
		{"state", "--server", baseURL, "--client-cert", files.clientCert},
		{"state", "--server", baseURL, "--client-key", files.clientKey},
	} {
		out.Reset()
		errOut.Reset()
		if code := runWithIO(args, &out, &errOut); code != exitUsage {
			t.Fatalf("args %v code=%d out=%s err=%s", args, code, out.String(), errOut.String())
		}
	}

	// Bad CA PEM and missing client cert files are usage errors.
	badCA := filepath.Join(t.TempDir(), "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("not pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"state", "--server", baseURL, "--ca", badCA},
		{"state", "--server", baseURL, "--ca", files.ca, "--client-cert", "/nonexistent/c.crt", "--client-key", files.clientKey},
	} {
		out.Reset()
		errOut.Reset()
		if code := runWithIO(args, &out, &errOut); code != exitUsage {
			t.Fatalf("args %v code=%d out=%s err=%s", args, code, out.String(), errOut.String())
		}
	}
}

func TestExtractGlobalsTLSFlags(t *testing.T) {
	g, rest, err := extractGlobals([]string{
		"--ca", "ca.pem", "state", "--client-cert=cert.pem", "--client-key", "key.pem",
	})
	if err != nil {
		t.Fatal(err)
	}
	if g.ca != "ca.pem" || g.clientCert != "cert.pem" || g.clientKey != "key.pem" || strings.Join(rest, ",") != "state" {
		t.Fatalf("g=%+v rest=%v", g, rest)
	}
	if _, _, err := extractGlobals([]string{"state", "--client-cert"}); err == nil {
		t.Fatal("missing TLS flag value must error")
	}
}
