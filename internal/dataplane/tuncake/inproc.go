package tuncake

import (
	"context"
	"errors"
	"fmt"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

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
	caps, err := p.engine.Capabilities(ctx)
	if err != nil {
		return apiv1.Capabilities{}, err
	}
	if err := caps.Validate(); err != nil {
		return apiv1.Capabilities{}, fmt.Errorf("%w: %v", public.ErrUnsupported, err)
	}
	return caps, nil
}

// Apply 实现 dataplane.DataPlane；DTO 校验与代际校验统一在适配层完成。
func (p *InProc) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	if p == nil || p.engine == nil {
		return public.ApplyResult{}, errors.New("tuncake: nil engine")
	}
	if err := req.Validate(); err != nil {
		return public.ApplyResult{}, err
	}
	res, err := p.engine.Apply(ctx, req)
	if err != nil {
		return res, err
	}
	if !res.Accepted {
		return res, fmt.Errorf("%w: engine rejected the config", public.ErrRejected)
	}
	if res.AppliedGeneration != 0 && res.AppliedGeneration != req.Generation {
		return res, fmt.Errorf("%w: engine applied generation %d, want %d",
			public.ErrConflict, res.AppliedGeneration, req.Generation)
	}
	return res, nil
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
