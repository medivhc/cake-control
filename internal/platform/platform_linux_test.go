//go:build linux && !android

package platform

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
)

func TestDefaultPathsFollowRoot(t *testing.T) {
	old := linuxPathRoot
	linuxPathRoot = "/opt/cake-root/"
	t.Cleanup(func() { linuxPathRoot = old })
	got := DefaultPaths()
	if got.ConfigFile != "/opt/cake-root/etc/cake-control/config.yaml" ||
		got.DBPath != "/opt/cake-root/var/lib/cake-control/state.db" ||
		got.Socket != "/opt/cake-root/run/cake-control/control.sock" ||
		got.LogDir != "/opt/cake-root/var/log/cake-control" {
		t.Fatalf("paths = %+v", got)
	}
}

func TestDialLocalConnectsUnixSocket(t *testing.T) {
	path := t.TempDir() + "/local.sock"
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_, err = io.WriteString(conn, "ok")
		done <- err
	}()
	conn, err := DialLocal(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || string(body) != "ok" {
		t.Fatalf("read %q err=%v", body, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNotifyReadyWithoutSocketAndServiceCancellation(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	NotifyReady()

	svc := NewService()
	if _, ok := svc.(Reloadable); !ok {
		t.Fatal("Linux service must implement Reloadable")
	}
	boom := errors.New("serve failed")
	if err := svc.Run(context.Background(), func(context.Context) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("Run err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := svc.(Reloadable).RunWithReload(ctx, func(c context.Context) error {
		<-c.Done()
		return c.Err()
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWithReload canceled err = %v", err)
	}
}
