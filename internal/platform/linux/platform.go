//go:build linux && !android

// Package linux 是 Linux daemon/systemd 适配器。
// 见 docs/DESIGN.md §9.2。
package linux

import (
	"github.com/medivhc/cake-control/internal/platform"
)

// Name 返回平台标识。
func Name() string { return "linux" }

// Features 返回 Linux 具备的能力位。
func Features() []string {
	return []string{"systemd-notify", "unix-socket", "so-peercred", "sighup-reload"}
}

// NewService 返回 Linux systemd/daemon 生命周期适配器。
func NewService() platform.Service { return platform.NewService() }
