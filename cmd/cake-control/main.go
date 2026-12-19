// Command cake-control 是 Linux daemon / Windows Service 的入口。
//
// 装配顺序见 docs/DESIGN.md §9.5：读配置 → 打开 DB/迁移/controller →
// 启动数据面与后台 reconciler/telemetry → 启动本地控制面 server →
// 由平台 Service 处理信号/服务控制/生命周期。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/medivhc/cake-control/control"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/dataplane/tuncake"
	"github.com/medivhc/cake-control/internal/platform"
	"github.com/medivhc/cake-control/internal/server"
	"github.com/medivhc/cake-control/internal/version"
)

func main() { os.Exit(run(os.Args[1:])) }

type cliOptions struct {
	configPath string
	dbPath     string
	listen     string
	socket     string
	dataplane  string
}

func run(args []string) int {
	fs := flag.NewFlagSet("cake-control", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		opts        cliOptions
		showVersion = fs.Bool("version", false, "打印版本后退出")
	)
	fs.StringVar(&opts.configPath, "config", "", "运行时配置文件（YAML 或 JSON）")
	fs.StringVar(&opts.dbPath, "db", "", "覆盖数据库路径")
	fs.StringVar(&opts.listen, "listen", "", "覆盖监听地址（loopback TCP 开发模式，需 auth_token）")
	fs.StringVar(&opts.socket, "socket", "", "覆盖本地端点（Unix socket 或 Windows named pipe）")
	fs.StringVar(&opts.dataplane, "dataplane", "", "覆盖 tun-cake admin socket（空表示仅管理策略）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Printf("cake-control %s (%s)\n", version.Version, version.Commit)
		return 0
	}

	cfg, configPath, err := loadConfig(opts)
	if err != nil {
		slog.Error("load config", "err", err)
		return 1
	}
	level := new(slog.LevelVar)
	setLogLevel(level, cfg.LogLevel)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	d, err := newDaemon(cfg, configPath, opts, level)
	if err != nil {
		slog.Error("init controller", "err", err)
		return 1
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.ctrl.Close(closeCtx); err != nil {
			slog.Error("close controller", "err", err)
		}
	}()

	svc := platform.NewService()
	var runErr error
	if r, ok := svc.(platform.Reloadable); ok {
		runErr = r.RunWithReload(context.Background(), d.serve, d.reload)
	} else {
		runErr = svc.Run(context.Background(), d.serve)
	}
	if runErr != nil {
		slog.Error("cake-control stopped with error", "err", runErr)
		return 1
	}
	return 0
}

// loadConfig 合并平台默认路径、配置文件与 CLI 覆盖。
func loadConfig(opts cliOptions) (config.Config, string, error) {
	paths := platform.DefaultPaths()
	cfg := config.Default()
	if paths.DBPath != "" {
		cfg.DBPath = paths.DBPath
	}
	if paths.Socket != "" {
		cfg.Socket = paths.Socket
	}
	configPath := opts.configPath
	if configPath == "" && paths.ConfigFile != "" {
		if _, err := os.Stat(paths.ConfigFile); err == nil {
			configPath = paths.ConfigFile
		}
	}
	if configPath != "" {
		loaded, err := config.Load(configPath)
		if err != nil {
			return config.Config{}, "", err
		}
		if loaded.Socket == "" && paths.Socket != "" {
			loaded.Socket = paths.Socket
		}
		cfg = loaded
	}
	if opts.dbPath != "" {
		cfg.DBPath = opts.dbPath
	}
	if opts.listen != "" {
		cfg.Listen = opts.listen
	}
	if opts.socket != "" {
		cfg.Socket = opts.socket
	}
	if opts.dataplane != "" {
		cfg.DataplaneSocket = opts.dataplane
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, "", err
	}
	return cfg, configPath, nil
}

type daemon struct {
	ctrl    *control.Controller
	cfgPath string
	opts    cliOptions
	level   *slog.LevelVar

	mu        sync.RWMutex
	cfg       config.Config
	transport *server.ReloadableTransport
	ready     chan struct{}
}

func newDaemon(cfg config.Config, configPath string, opts cliOptions, level *slog.LevelVar) (*daemon, error) {
	var dp dataplane.DataPlane
	if strings.TrimSpace(cfg.DataplaneSocket) != "" {
		dp = tuncake.NewUnix(strings.TrimSpace(cfg.DataplaneSocket))
	}
	requireDataPlane := cfg.RequireDataPlane
	retention := control.RetentionPolicy{
		AuditDays:     cfg.Retention.AuditDays,
		EventsDays:    cfg.Retention.EventsDays,
		SamplesDays:   cfg.Retention.SamplesDays,
		TelemetryDays: cfg.Retention.TelemetryDays,
	}
	ctrl, err := control.New(control.Options{
		DBPath:    cfg.DBPath,
		DataPlane: dp,
		// daemon 需要后台 autorate tick；策略级 autorate 默认仍为 off，
		// 只有显式配置/切换模式后才调整速率。
		Autorate:         true,
		Tick:             time.Duration(cfg.TickMS) * time.Millisecond,
		ApplyTimeout:     time.Duration(cfg.ApplyTimeoutMS) * time.Millisecond,
		RequireDataPlane: &requireDataPlane,
		Retention:        &retention,
	})
	if err != nil {
		return nil, err
	}
	if level == nil {
		level = new(slog.LevelVar)
		setLogLevel(level, cfg.LogLevel)
	}
	return &daemon{ctrl: ctrl, cfgPath: configPath, opts: opts, level: level, cfg: cfg, ready: make(chan struct{})}, nil
}

func (d *daemon) currentConfig() config.Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg
}

// serve 启动 controller 后台循环并在配置的传输上提供 HTTP API。
func (d *daemon) serve(ctx context.Context) error {
	if err := d.ctrl.Start(ctx); err != nil {
		return fmt.Errorf("cake-control: start controller: %w", err)
	}
	d.mu.Lock()
	cfg := d.cfg
	tr, err := server.ListenReloadable(cfg, d.ctrl.Handler(version.Version, version.Commit))
	if err != nil {
		d.mu.Unlock()
		return err
	}
	d.transport = tr
	d.mu.Unlock()
	ln, handler := tr.Listener(), tr.Handler()
	defer ln.Close()
	if d.ready != nil {
		close(d.ready)
	}
	platform.NotifyReady()
	slog.Info("control plane listening", "network", ln.Addr().Network(), "addr", ln.Addr().String(),
		"tcp", strings.TrimSpace(cfg.Listen) != "", "tls", cfg.TLSConfigured(), "platform", platform.Detect().OS)

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down control plane")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
			return fmt.Errorf("cake-control: shutdown: %w", err)
		}
		return <-errCh
	}
}

// reload 响应 SIGHUP：热更新 log_level 与 TCP/mTLS 传输凭证（TLS 证书/
// 客户端 CA/ACL/auth_token）；涉及 DB/端点/数据面或传输模式切换时显式拒绝
// 并要求重启；校验或加载失败时保持现有生效配置不变。
func (d *daemon) reload() error {
	if d.cfgPath == "" {
		return errors.New("cake-control: reload requires -config or a platform config file")
	}
	loaded, _, err := loadConfig(cliOptions{
		configPath: d.cfgPath, dbPath: d.opts.dbPath, listen: d.opts.listen,
		socket: d.opts.socket, dataplane: d.opts.dataplane,
	})
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cur := d.cfg
	if err := checkReloadable(cur, loaded); err != nil {
		return err
	}
	credentialsChanged := cur.AuthToken != loaded.AuthToken ||
		cur.TLSCertFile != loaded.TLSCertFile || cur.TLSKeyFile != loaded.TLSKeyFile ||
		cur.TLSClientCAFile != loaded.TLSClientCAFile || cur.TLSCRLFile != loaded.TLSCRLFile ||
		!slices.Equal(cur.TLSAllowedClients, loaded.TLSAllowedClients) ||
		!sameTLSRBAC(cur.TLSRBAC, loaded.TLSRBAC)
	if d.transport != nil {
		if err := d.transport.Reload(loaded); err != nil {
			return fmt.Errorf("cake-control: reload transport: %w", err)
		}
	}
	d.cfg = loaded
	if cur.LogLevel != loaded.LogLevel {
		setLogLevel(d.level, loaded.LogLevel)
		slog.Info("runtime log level reloaded", "log_level", loaded.LogLevel)
	}
	if credentialsChanged {
		slog.Info("runtime transport credentials reloaded", "tls", loaded.TLSConfigured(), "allowed_clients", len(loaded.TLSAllowedClients))
	}
	return nil
}

func checkReloadable(cur, next config.Config) error {
	if cur.DBPath != next.DBPath || cur.Socket != next.Socket ||
		cur.Listen != next.Listen || cur.DataplaneSocket != next.DataplaneSocket {
		return errors.New("cake-control: db_path/socket/listen/dataplane_socket changes require restart")
	}
	tlsChanged := cur.TLSCertFile != next.TLSCertFile || cur.TLSKeyFile != next.TLSKeyFile ||
		cur.TLSClientCAFile != next.TLSClientCAFile || cur.TLSCRLFile != next.TLSCRLFile ||
		!slices.Equal(cur.TLSAllowedClients, next.TLSAllowedClients) ||
		!sameTLSRBAC(cur.TLSRBAC, next.TLSRBAC)
	if cur.AuthToken != next.AuthToken || tlsChanged {
		if strings.TrimSpace(cur.Listen) == "" || strings.TrimSpace(next.Listen) == "" {
			return errors.New("cake-control: auth_token/tls changes require TCP listen; require restart")
		}
		if cur.TLSConfigured() != next.TLSConfigured() {
			return errors.New("cake-control: switching TLS mode requires restart")
		}
	}
	if cur.TickMS != next.TickMS || cur.ApplyTimeoutMS != next.ApplyTimeoutMS {
		return errors.New("cake-control: tick_ms/apply_timeout_ms changes require restart")
	}
	if cur.RequireDataPlane != next.RequireDataPlane {
		return errors.New("cake-control: require_dataplane changes require restart")
	}
	if cur.Retention != next.Retention {
		return errors.New("cake-control: retention changes require restart")
	}
	return nil
}

func sameTLSRBAC(a, b []config.RBACRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Client != b[i].Client ||
			!slices.Equal(a[i].Methods, b[i].Methods) ||
			!slices.Equal(a[i].Paths, b[i].Paths) {
			return false
		}
	}
	return true
}

func setLogLevel(level *slog.LevelVar, name string) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		level.Set(slog.LevelDebug)
	case "warn":
		level.Set(slog.LevelWarn)
	case "error":
		level.Set(slog.LevelError)
	default:
		level.Set(slog.LevelInfo)
	}
}
