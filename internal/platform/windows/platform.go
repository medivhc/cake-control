//go:build windows

// Package windows 是 Windows Service / named pipe 适配骨架。
// 见 docs/DESIGN.md §9.3。
package windows

import (
	"context"
	"errors"

	"golang.org/x/sys/windows/svc"

	"github.com/medivhc/cake-control/internal/platform"
)

// ServiceName 是 Windows 服务名。
const ServiceName = "cake-control"

// Name 返回平台标识。
func Name() string { return "windows" }

// Features 返回 Windows 具备的能力位。
func Features() []string { return []string{"windows-service", "named-pipe", "iphlpapi", "wintun"} }

// AcceptedControls 返回服务接受的控制命令；W-14 在 svc.Run 中使用。
func AcceptedControls() svc.Accepted { return svc.AcceptStop | svc.AcceptShutdown }

// NewService 返回 Windows Service 适配器骨架。
// TODO(W-14): 用 svc.Run(ServiceName, handler) 实现启动/停止/事件日志。
func NewService() platform.Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	_ = ctx
	_ = serve
	return errors.New("windows: W-14 service runner not implemented")
}
