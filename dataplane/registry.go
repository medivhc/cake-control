package dataplane

import "context"

// Registry 维护命名数据面；实现见 W-11。
// 见 docs/DESIGN.md §3.1。
type Registry interface {
	Register(dp DataPlane) error
	Get(name string) (DataPlane, bool)
	List() []DataPlane
	Close() error
}

// SupervisorState 是 Supervisor 对外可见的状态。
type SupervisorState struct {
	Name       string
	Up         bool
	Generation uint64
	LastError  string
}

// Supervisor 负责单个数据面的连接、重连与健康检查。
// 实现见 internal/dataplane（退避重连、hello/describe 对账与事件发布）。
type Supervisor interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	State() SupervisorState
	DataPlane() DataPlane
}
