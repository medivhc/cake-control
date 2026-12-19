//go:build windows

// Package windows 是 Windows Service / named pipe 适配器。
// 见 docs/DESIGN.md §9.3。
package windows

import (
	"golang.org/x/sys/windows/svc"

	"github.com/medivhc/cake-control/internal/platform"
)

// ServiceName 是 Windows 服务名。
const ServiceName = "cake-control"

// Name 返回平台标识。
func Name() string { return "windows" }

// Features 返回 Windows 具备的能力位。
func Features() []string { return []string{"windows-service", "named-pipe", "pipe-acl"} }

// AcceptedControls 返回服务接受的控制命令。
func AcceptedControls() svc.Accepted { return svc.AcceptStop | svc.AcceptShutdown }

// NewService 返回 Windows Service 适配器。
func NewService() platform.Service { return platform.NewService() }
