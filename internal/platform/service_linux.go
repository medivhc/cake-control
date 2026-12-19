//go:build linux && !android

package platform

import (
	"context"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
)

// NewService 返回 Linux daemon/systemd 生命周期适配器。
func NewService() Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	return service{}.RunWithReload(ctx, serve, nil)
}

// RunWithReload 处理 SIGTERM/SIGINT 优雅关闭和 SIGHUP 运行时配置重载，
// 并在 NOTIFY_SOCKET 存在时发送 systemd sd_notify 状态。
func (service) RunWithReload(ctx context.Context, serve func(context.Context) error, reload func() error) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	errCh := make(chan error, 1)
	go func() { errCh <- serve(runCtx) }()

	for {
		select {
		case err := <-errCh:
			return err
		case <-ctx.Done():
			notifySystemd("STOPPING=1")
			cancel()
			return <-errCh
		case sig := <-sigCh:
			switch sig {
			case syscall.SIGHUP:
				notifySystemd("RELOADING=1")
				if reload != nil {
					if err := reload(); err != nil {
						slog.Error("runtime config reload failed", "err", err)
					}
				}
				notifySystemd("READY=1")
			default:
				notifySystemd("STOPPING=1")
				cancel()
				return <-errCh
			}
		}
	}
}

// NotifyReady 向 systemd 发送 READY=1（未由 systemd 启动时为 no-op）。
func NotifyReady() { notifySystemd("READY=1") }

func notifySystemd(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	if addr[0] == '@' {
		addr = "\x00" + addr[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state))
}
