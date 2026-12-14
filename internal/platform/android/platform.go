//go:build android

// Package android 是 VpnService/gomobile 适配骨架。
// 见 docs/DESIGN.md §9.4。
package android

import (
	"context"
	"errors"

	"github.com/medivhc/cake-control/internal/platform"
)

// Name 返回平台标识。
func Name() string { return "android" }

// Features 返回 Android 具备的能力位。
func Features() []string { return []string{"vpnservice", "gomobile", "uid-owner", "vpn-dns"} }

// NewService 返回进程内生命周期适配器骨架。
// 实际由 VpnService onStart/onDestroy 调用 mobile.Start/Close。
func NewService() platform.Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	_ = ctx
	_ = serve
	return errors.New("android: W-14 VpnService runner not implemented")
}
