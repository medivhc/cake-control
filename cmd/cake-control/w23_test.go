package main

import (
	"strings"
	"testing"

	"github.com/medivhc/cake-control/internal/config"
)

func TestCheckReloadableAllowsCRLRotation(t *testing.T) {
	cur := config.Default()
	cur.Listen = "127.0.0.1:8443"
	cur.TLSCertFile = "/etc/cake/server.crt"
	cur.TLSKeyFile = "/etc/cake/server.key"
	cur.TLSClientCAFile = "/etc/cake/ca.crt"
	cur.TLSAllowedClients = []string{"alice"}
	next := cur
	next.TLSCRLFile = "/etc/cake/clients.crl"
	if err := checkReloadable(cur, next); err != nil {
		t.Fatalf("adding tls_crl_file rejected: %v", err)
	}
	next2 := next
	next2.TLSCRLFile = "/etc/cake/clients-new.crl"
	if err := checkReloadable(next, next2); err != nil {
		t.Fatalf("rotating tls_crl_file rejected: %v", err)
	}
	local := config.Default()
	localNext := local
	localNext.TLSCRLFile = "/etc/cake/clients.crl"
	if err := checkReloadable(local, localNext); err == nil || !strings.Contains(err.Error(), "require restart") {
		t.Fatalf("local CRL change err = %v", err)
	}
}
