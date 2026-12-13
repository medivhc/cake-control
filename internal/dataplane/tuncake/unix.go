package tuncake

import (
	"context"
	"sync"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

// UnixClient 是 tun-cake admin JSON-line 协议客户端骨架。
//
// 协议：每行一个 JSON 请求/响应，最大 1 MiB；op 为
// hello/describe/apply/snapshot/subscribe/ping。见 docs/DESIGN.md §6.2。
type UnixClient struct {
	mu     sync.Mutex
	socket string
	closed bool
}

// NewUnix 创建指向 admin socket 的客户端。
func NewUnix(socket string) *UnixClient { return &UnixClient{socket: socket} }

// Name 实现 dataplane.DataPlane。
func (c *UnixClient) Name() string { return "tuncake" }

// Capabilities 实现 dataplane.DataPlane。
// TODO(W-11): 发送 hello/describe，校验 proto 与 feature。
func (c *UnixClient) Capabilities(ctx context.Context) (apiv1.Capabilities, error) {
	_, _ = ctx, c.socket
	return apiv1.Capabilities{}, ErrNotImplemented
}

// Apply 实现 dataplane.DataPlane。
// TODO(W-11): CAS、幂等键、dry-run、超时后 describe 对账。
func (c *UnixClient) Apply(ctx context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	_, _ = ctx, req
	return public.ApplyResult{}, ErrNotImplemented
}

// Snapshot 实现 dataplane.DataPlane。
// TODO(W-11)。
func (c *UnixClient) Snapshot(ctx context.Context) (public.Snapshot, error) {
	_ = ctx
	return public.Snapshot{}, ErrNotImplemented
}

// Subscribe 实现 dataplane.DataPlane。
// TODO(W-11): subscribe 事件流；不支持时保持 ErrUnsupported。
func (c *UnixClient) Subscribe(ctx context.Context) (<-chan public.Event, error) {
	_ = ctx
	return nil, public.ErrUnsupported
}

// Close 关闭连接。
func (c *UnixClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}
