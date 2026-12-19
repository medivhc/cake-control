//go:build !linux && !windows && !android

package platform

import (
	"context"
	"errors"
)

// NewService 在非目标平台显式返回不支持，不伪造后台服务。
func NewService() Service { return service{} }

type service struct{}

func (service) Run(ctx context.Context, serve func(context.Context) error) error {
	_ = ctx
	_ = serve
	return errors.New("platform: service lifecycle is not supported on this OS")
}

// NotifyReady 在非 systemd 平台上为 no-op。
func NotifyReady() {}
