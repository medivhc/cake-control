package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/medivhc/cake-control/internal/config"
)

func TestListenTCPRequiresBearerToken(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.AuthToken = ""
	if _, _, err := Listen(cfg, h); err == nil {
		t.Fatal("TCP listen without auth_token must fail")
	}
	cfg.AuthToken = "secret"
	ln, wrapped, err := Listen(cfg, h)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if wrapped == nil {
		t.Fatal("nil wrapped handler")
	}
	// Missing/wrong token rejected; valid token reaches handler.
	for _, tc := range []struct {
		auth string
		want int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer wrong", http.StatusUnauthorized},
		{"Bearer secret", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/healthz", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("auth %q status = %d, want %d", tc.auth, rec.Code, tc.want)
		}
	}
}

func TestPeerAllowedRejectsNilAndTCP(t *testing.T) {
	if PeerAllowed(nil) {
		t.Fatal("nil conn must be denied")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if PeerAllowed(server) {
		t.Fatal("TCP conn must not be treated as local authenticated peer")
	}
}
