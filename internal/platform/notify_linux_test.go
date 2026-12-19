//go:build linux && !android

package platform

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestNotifySystemdSendsState(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "notify.sock")
	addr, err := net.ResolveUnixAddr("unixgram", sock)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("NOTIFY_SOCKET", sock)

	NotifyReady()
	_ = ln.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, _, err := ln.ReadFromUnix(buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "READY=1" {
		t.Fatalf("notify payload = %q, want READY=1", got)
	}
}
