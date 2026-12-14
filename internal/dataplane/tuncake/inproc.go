package tuncake

import (
	"context"
	"errors"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

// ErrNotImplemented 表示 W-11 尚未实现。
var ErrNotImplemented = errors.New("tuncake: W-11 not implemented")

// Engine 是 tun-cake 公共 facade 的最小形状。
// 宿主（fwdstack/Android）负责构造并注入，cake-control 不 import internal。
type Engine interface {
	Capabilities(ctx context.Context) (apiv1.Capabilities, error)
	Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error)
	Snapshot(ctx context.Context) (public.Snapshot, error)
	Close() error
}

// InProc 把进程内 Engine 适配为 DataPlane。
type InProc struct {
	engine Engine
}

// NewInProc 创建进程内适配器。
func NewInProc(engine Engine) *InProc { return &InProc{engine: engine} }

// Name 实现 dataplane.DataPlane。
func (p *InProc) Name() string { return "tuncake" }

// Capabilities 实现 dataplane.DataPlane。
func (p *InProc) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	if p == nil || p.engine == nil {
		return apiv1.Capabilities{}, errors.New("tuncake: nil engine")
	}
	return p.engine.Capabilities(ctx)
}

// Apply 实现 dataplane.DataPlane；DTO→tun-cake Config 的映射在 W-11。
func (p *InProc) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	if p == nil || p.engine == nil {
		return public.ApplyResult{}, errors.New("tuncake: nil engine")
	}
	return p.engine.Apply(ctx, req)
}

// Snapshot 实现 dataplane.DataPlane。
func (p *InProc) Snapshot(ctx context.Context) (public.Snapshot, error) {
	if p == nil || p.engine == nil {
		return public.Snapshot{}, errors.New("tuncake: nil engine")
	}
	return p.engine.Snapshot(ctx)
}

// Subscribe 暂不支持，调用方退回轮询。
func (p *InProc) Subscribe(ctx context.Context) (<-chan public.Event, error) {
	_ = ctx
	return nil, public.ErrUnsupported
}

// Close 关闭引擎。
func (p *InProc) Close() error {
	if p == nil || p.engine == nil {
		return nil
	}
	return p.engine.Close()
}
