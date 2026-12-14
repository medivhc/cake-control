// Command cake-control 是 Linux daemon / Windows Service 的入口。
//
// 当前装配 config → control.Controller → 信号等待；server/telemetry/
// platform service 与本地 socket 认证的正式接入在 W-14。见 docs/DESIGN.md §9.5。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/medivhc/cake-control/control"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/platform"
	"github.com/medivhc/cake-control/internal/version"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	fs := flag.NewFlagSet("cake-control", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		configPath  = fs.String("config", "", "运行时配置文件（JSON；W-14 起支持 YAML）")
		dbPath      = fs.String("db", "", "覆盖数据库路径")
		listen      = fs.String("listen", "", "覆盖监听地址（默认本地 socket）")
		showVersion = fs.Bool("version", false, "打印版本后退出")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Printf("cake-control %s (%s)\n", version.Version, version.Commit)
		return 0
	}

	cfg := config.Default()
	if p := platform.DefaultPaths(); p.DBPath != "" {
		cfg.DBPath = p.DBPath
	}
	if *configPath != "" {
		loaded, err := config.Load(*configPath)
		if err != nil {
			slog.Error("load config", "err", err)
			return 1
		}
		cfg = loaded
	}
	if *dbPath != "" {
		cfg.DBPath = *dbPath
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if err := cfg.Validate(); err != nil {
		slog.Error("invalid config", "err", err)
		return 1
	}

	ctrl, err := control.New(control.Options{DBPath: cfg.DBPath})
	if err != nil {
		slog.Error("init controller", "err", err)
		return 1
	}
	defer ctrl.Close(context.Background())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ctrl.Start(ctx); err != nil {
		slog.Error("start controller", "err", err)
		return 1
	}
	// TODO(W-14): 启动 platform.Service + server；认证完成前不暴露本地 socket。
	<-ctx.Done()
	return 0
}
