//go:build !windows

package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalUnixSocketTransport(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/state" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("local socket request unexpectedly carries Authorization")
		}
		_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","status":"applied"}`))
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	}()

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"state", "--socket", sock}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"status":"applied"`) {
		t.Fatalf("state code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
}

func TestEventsFollowOverLocalUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" || r.URL.Query().Get("stream") != "1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(": connected\n\ndata: {\"Code\":\"unix.event\"}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	}()

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"events", "--follow", "--socket", sock}, &out, &errOut)
	if code != exitOK || strings.TrimSpace(out.String()) != `{"Code":"unix.event"}` {
		t.Fatalf("follow code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
}
