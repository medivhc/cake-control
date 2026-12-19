package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/config"
)

func writeTestConfig(t *testing.T, path, socket, logLevel string) {
	t.Helper()
	body := "db_path: " + filepath.Join(filepath.Dir(path), "state.db") + "\n" +
		"socket: " + socket + "\n" +
		"tick_ms: 50\napply_timeout_ms: 1000\nlog_level: " + logLevel + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonServesLocalSocketAndReloadsLogLevel(t *testing.T) {
	if testing.Short() {
		t.Skip("integration-style daemon lifecycle")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "control.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	writeTestConfig(t, cfgPath, sock, "info")

	cfg, resolved, err := loadConfig(cliOptions{configPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != cfgPath || cfg.Socket != sock {
		t.Fatalf("config = %+v path=%q", cfg, resolved)
	}
	level := new(slog.LevelVar)
	level.Set(slog.LevelInfo)
	d, err := newDaemon(cfg, resolved, cliOptions{configPath: cfgPath}, level)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.serve(ctx) }()

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", sock)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	select {
	case <-d.ready:
	case err := <-done:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	resp, err := client.Get("http://unix/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("version status = %d body=%s", resp.StatusCode, body)
	}
	var versionResp map[string]any
	if err := json.Unmarshal(body, &versionResp); err != nil {
		t.Fatalf("version body %s: %v", body, err)
	}
	if versionResp["apiVersion"] == "" || versionResp["version"] == nil {
		t.Fatalf("version = %+v", versionResp)
	}
	// State endpoint is wired through the controller.
	resp, err = client.Get("http://unix/v1/state")
	if err != nil {
		t.Fatal(err)
	}
	stateBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(stateBody), `"apiVersion"`) {
		t.Fatalf("state = %d %s", resp.StatusCode, stateBody)
	}

	// SIGHUP-equivalent reload: log_level hot updates; transport changes reject.
	writeTestConfig(t, cfgPath, sock, "debug")
	if err := d.reload(); err != nil {
		t.Fatal(err)
	}
	if got := d.currentConfig().LogLevel; got != "debug" || level.Level() != slog.LevelDebug {
		t.Fatalf("log_level=%q level=%v", got, level.Level())
	}
	writeTestConfig(t, cfgPath, filepath.Join(dir, "other.sock"), "debug")
	if err := d.reload(); err == nil || !strings.Contains(err.Error(), "require restart") {
		t.Fatalf("socket change reload err = %v", err)
	}
	if got := d.currentConfig().Socket; got != sock {
		t.Fatalf("socket changed on rejected reload: %q", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not shut down")
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := d.ctrl.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket not cleaned up: %v", err)
	}
}

func TestLoadConfigRejectsTCPWithoutToken(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "db_path: " + filepath.Join(dir, "state.db") + "\nlisten: 127.0.0.1:0\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadConfig(cliOptions{configPath: cfgPath}); err == nil {
		t.Fatal("TCP listen without auth_token must be rejected")
	}
	// Valid loopback TCP config loads.
	body += "auth_token: secret\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := loadConfig(cliOptions{configPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:0" || cfg.AuthToken != "secret" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestCheckReloadableRejectsRequireDataPlaneChange(t *testing.T) {
	cur := config.Default()
	next := cur
	next.RequireDataPlane = !cur.RequireDataPlane
	if err := checkReloadable(cur, next); err == nil || !strings.Contains(err.Error(), "require_dataplane") {
		t.Fatalf("checkReloadable err = %v", err)
	}
	next = cur
	next.LogLevel = "debug"
	if err := checkReloadable(cur, next); err != nil {
		t.Fatalf("log level reload was rejected: %v", err)
	}
	next.Retention.EventsDays++
	if err := checkReloadable(cur, next); err == nil || !strings.Contains(err.Error(), "retention") {
		t.Fatalf("retention change err = %v", err)
	}
	next = cur
	next.AuthToken = "rotated"
	if err := checkReloadable(cur, next); err == nil || !strings.Contains(err.Error(), "auth_token") {
		t.Fatalf("auth_token change err = %v", err)
	}
	next = cur
	next.TLSCertFile = "/etc/cake/server.crt"
	if err := checkReloadable(cur, next); err == nil || !strings.Contains(err.Error(), "tls") {
		t.Fatalf("tls change err = %v", err)
	}
	next = cur
	next.TLSAllowedClients = []string{"ops"}
	if err := checkReloadable(cur, next); err == nil || !strings.Contains(err.Error(), "tls") {
		t.Fatalf("tls acl change err = %v", err)
	}

	// TCP 模式：auth_token 与 TLS/ACL 凭证允许无重启热更新。
	tcp := config.Default()
	tcp.Listen = "127.0.0.1:8080"
	tcp.AuthToken = "one"
	rotatedToken := tcp
	rotatedToken.AuthToken = "two"
	if err := checkReloadable(tcp, rotatedToken); err != nil {
		t.Fatalf("TCP token rotation rejected: %v", err)
	}
	mtlsCfg := tcp
	mtlsCfg.TLSCertFile = "/etc/cake/server.crt"
	mtlsCfg.TLSKeyFile = "/etc/cake/server.key"
	mtlsCfg.TLSClientCAFile = "/etc/cake/ca.crt"
	mtlsCfg.TLSAllowedClients = []string{"alice"}
	rotatedTLS := mtlsCfg
	rotatedTLS.TLSCertFile = "/etc/cake/server-new.crt"
	rotatedTLS.TLSKeyFile = "/etc/cake/server-new.key"
	rotatedTLS.TLSClientCAFile = "/etc/cake/ca-new.crt"
	rotatedTLS.TLSAllowedClients = []string{"bob"}
	rotatedTLS.AuthToken = "three"
	if err := checkReloadable(mtlsCfg, rotatedTLS); err != nil {
		t.Fatalf("mTLS credential rotation rejected: %v", err)
	}
	switchedMode := rotatedTLS
	switchedMode.TLSCertFile = ""
	switchedMode.TLSKeyFile = ""
	switchedMode.TLSClientCAFile = ""
	switchedMode.TLSAllowedClients = nil
	if err := checkReloadable(rotatedTLS, switchedMode); err == nil || !strings.Contains(err.Error(), "switching TLS mode") {
		t.Fatalf("TLS mode switch err = %v", err)
	}
}

func writeTCPTestConfig(t *testing.T, path, listen, token string) {
	t.Helper()
	body := "db_path: " + filepath.Join(filepath.Dir(path), "state.db") + "\n" +
		"listen: " + listen + "\n" +
		"auth_token: " + token + "\n" +
		"tick_ms: 50\napply_timeout_ms: 1000\nlog_level: info\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonHotReloadsTCPToken(t *testing.T) {
	if testing.Short() {
		t.Skip("integration-style daemon lifecycle")
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeTCPTestConfig(t, cfgPath, "127.0.0.1:0", "token-one")

	cfg, resolved, err := loadConfig(cliOptions{configPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	level := new(slog.LevelVar)
	d, err := newDaemon(cfg, resolved, cliOptions{configPath: cfgPath}, level)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.serve(ctx) }()
	select {
	case <-d.ready:
	case err := <-done:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	d.mu.RLock()
	tr := d.transport
	d.mu.RUnlock()
	if tr == nil {
		t.Fatal("daemon transport not set")
	}
	addr := tr.Listener().Addr().String()
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	defer client.CloseIdleConnections()
	getStatus := func(token string) (int, error) {
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/version", nil)
		if err != nil {
			return 0, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	if status, err := getStatus("token-one"); err != nil || status != http.StatusOK {
		t.Fatalf("initial TCP token = %d err=%v", status, err)
	}
	if status, err := getStatus("wrong"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("wrong TCP token = %d err=%v", status, err)
	}

	writeTCPTestConfig(t, cfgPath, "127.0.0.1:0", "token-two")
	if err := d.reload(); err != nil {
		t.Fatalf("reload TCP token: %v", err)
	}
	if status, err := getStatus("token-one"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("old TCP token after reload = %d err=%v", status, err)
	}
	if status, err := getStatus("token-two"); err != nil || status != http.StatusOK {
		t.Fatalf("new TCP token after reload = %d err=%v", status, err)
	}

	// 监听地址变更被拒绝且不改变生效配置/凭证。
	writeTCPTestConfig(t, cfgPath, "127.0.0.1:1", "token-three")
	if err := d.reload(); err == nil || !strings.Contains(err.Error(), "require restart") {
		t.Fatalf("listen change reload err = %v", err)
	}
	if got := d.currentConfig().AuthToken; got != "token-two" {
		t.Fatalf("auth token changed on rejected reload: %q", got)
	}
	if status, err := getStatus("token-two"); err != nil || status != http.StatusOK {
		t.Fatalf("token after rejected reload = %d err=%v", status, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not shut down")
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	if err := d.ctrl.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
}
