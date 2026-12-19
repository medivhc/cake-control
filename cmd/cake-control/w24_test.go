package main

import (
	"strings"
	"testing"

	"github.com/medivhc/cake-control/internal/config"
)

func TestCheckReloadableTLSRBAC(t *testing.T) {
	cur := config.Default()
	cur.Listen = "127.0.0.1:8443"
	cur.TLSCertFile = "/etc/cake/server.crt"
	cur.TLSKeyFile = "/etc/cake/server.key"
	cur.TLSClientCAFile = "/etc/cake/ca.crt"
	cur.TLSAllowedClients = []string{"alice", "bob"}
	cur.TLSRBAC = []config.RBACRule{
		{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}},
		{Client: "bob", Methods: []string{"*"}, Paths: []string{"*"}},
	}
	if err := cur.Validate(); err != nil {
		t.Fatal(err)
	}
	changed := cur
	changed.TLSRBAC = append([]config.RBACRule(nil), cur.TLSRBAC...)
	changed.TLSRBAC[0].Methods = []string{"GET", "POST"}
	if err := checkReloadable(cur, changed); err != nil {
		t.Fatalf("RBAC method change rejected in mTLS mode: %v", err)
	}
	changedPaths := cur
	changedPaths.TLSRBAC = append([]config.RBACRule(nil), cur.TLSRBAC...)
	changedPaths.TLSRBAC[0].Paths = []string{"/v1/links"}
	if err := checkReloadable(cur, changedPaths); err != nil {
		t.Fatalf("RBAC path change rejected in mTLS mode: %v", err)
	}
	removed := cur
	removed.TLSRBAC = nil
	if err := checkReloadable(cur, removed); err != nil {
		t.Fatalf("RBAC removal rejected in mTLS mode: %v", err)
	}

	local := config.Default()
	localNext := local
	localNext.TLSRBAC = []config.RBACRule{{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}}}
	if err := checkReloadable(local, localNext); err == nil || !strings.Contains(err.Error(), "require restart") {
		t.Fatalf("local RBAC change err = %v", err)
	}
}

func TestSameTLSRBAC(t *testing.T) {
	a := []config.RBACRule{{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}}}
	if !sameTLSRBAC(a, a) || !sameTLSRBAC(nil, nil) {
		t.Fatal("identical RBAC should compare equal")
	}
	cases := [][]config.RBACRule{
		nil,
		{{Client: "bob", Methods: []string{"GET"}, Paths: []string{"/v1/state"}}},
		{{Client: "alice", Methods: []string{"POST"}, Paths: []string{"/v1/state"}}},
		{{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/links"}}},
		{{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}}, {Client: "bob", Methods: []string{"GET"}, Paths: []string{"/"}}},
	}
	for i, other := range cases {
		if sameTLSRBAC(a, other) {
			t.Errorf("case %d should differ: %+v", i, other)
		}
	}
}
