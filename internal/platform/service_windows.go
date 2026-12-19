//go:build windows

package platform

import (
	"context"
	"log/slog"
	"os"
	"os/signal"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

// ServiceName 是 Windows 服务名。
const ServiceName = "cake-control"

// NewService 返回 Windows Service 适配器（服务名 cake-control）。
func NewService() Service { return service{} }

type service struct{}

// Run 在 Windows Service 控制管理器下使用 svc.Run；交互式控制台运行时
// 直接执行 serve，便于本地调试。
func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if !isSvc {
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		return serve(ctx)
	}
	return svc.Run(ServiceName, &serviceHandler{serve: serve})
}

// NotifyReady 在 Windows 上无 systemd；no-op。
func NotifyReady() {}

type serviceHandler struct {
	serve func(context.Context) error
}

func (h *serviceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- h.serve(ctx) }()

	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	logEvent("started")

	for {
		select {
		case err := <-errCh:
			changes <- svc.Status{State: svc.StopPending}
			logEvent("stopped")
			if err != nil {
				slog.Error("service stopped with error", "err", err)
				logEvent("stopped with error: " + err.Error())
				return false, 1
			}
			return false, 0
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				changes <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				err := <-errCh
				logEvent("stopped")
				if err != nil {
					slog.Error("service stopped with error", "err", err)
					logEvent("stopped with error: " + err.Error())
					return false, 1
				}
				return false, 0
			}
		}
	}
}

// logEvent 尽量写入 Application 事件日志；事件源未注册时静默忽略。
func logEvent(msg string) {
	el, err := eventlog.Open(ServiceName)
	if err != nil {
		return
	}
	defer el.Close()
	_ = el.Info(1, msg)
}
