//go:build android

package platform

import "context"

// NewService 返回 Android 进程内生命周期适配器；VpnService.onStart/onDestroy
// 通过 mobile.Start/Stop 驱动，ctx 由宿主取消。
func NewService() Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	return serve(ctx)
}

// NotifyReady 在 Android 上无 systemd；no-op。
func NotifyReady() {}
