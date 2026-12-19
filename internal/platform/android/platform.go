//go:build android

// Package android 是 VpnService/gomobile 适配器。
// 见 docs/DESIGN.md §9.4。
package android

import (
	"github.com/medivhc/cake-control/internal/platform"
)

// Name 返回平台标识。
func Name() string { return "android" }

// Features 返回 Android 具备的能力位。
func Features() []string { return []string{"gomobile", "embedded-controller"} }

// NewService 返回进程内生命周期适配器；实际由 VpnService onStart/onDestroy
// 调用 mobile.Start/Stop。
func NewService() platform.Service { return platform.NewService() }
