//go:build linux && !android

// Package linux 是 Linux daemon/systemd 适配骨架。
// 见 docs/DESIGN.md §9.2。
package linux

import (
	"context"

	"github.com/medivhc/cake-control/internal/platform"
)

// Name 返回平台标识。
func Name() string { return "linux" }

// Features 返回 Linux 具备的能力位。
func Features() []string { return []string{"systemd", "netlink", "proc-owner", "unix-socket"} }

// NewService 返回最小 Service：直接执行 serve，由外部 systemd 管理信号。
// TODO(W-14): 接入 sd_notify、SIGHUP 重新加载与非 root capabilities。
func NewService() platform.Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error { return serve(ctx) }
