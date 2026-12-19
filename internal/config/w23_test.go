package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTLSCRLFileConfig(t *testing.T) {
	cfg := Default()
	cfg.DBPath = "/tmp/state.db"
	cfg.Listen = "127.0.0.1:8443"
	cfg.TLSCertFile = "/etc/cake/server.crt"
	cfg.TLSKeyFile = "/etc/cake/server.key"
	cfg.TLSClientCAFile = "/etc/cake/ca.crt"
	cfg.TLSCRLFile = "/etc/cake/clients.crl"
	cfg.TLSAllowedClients = []string{"alice"}
	if !cfg.TLSConfigured() {
		t.Fatal("tls_crl_file should participate in TLSConfigured")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid CRL config rejected: %v", err)
	}

	broken := cfg
	broken.TLSCertFile = ""
	broken.TLSKeyFile = ""
	broken.TLSClientCAFile = ""
	if err := broken.Validate(); err == nil || !strings.Contains(err.Error(), "tls_cert_file") {
		t.Fatalf("CRL without mTLS material err = %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := "db_path: " + filepath.Join(dir, "state.db") + "\n" +
		"listen: 127.0.0.1:8443\n" +
		"tls_cert_file: /etc/cake/server.crt\n" +
		"tls_key_file: /etc/cake/server.key\n" +
		"tls_client_ca_file: /etc/cake/ca.crt\n" +
		"tls_crl_file: /etc/cake/clients.crl\n" +
		"tls_allowed_clients:\n  - alice\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("load YAML with tls_crl_file: %v", err)
	}
	if loaded.TLSCRLFile != "/etc/cake/clients.crl" {
		t.Fatalf("TLSCRLFile = %q", loaded.TLSCRLFile)
	}
}
