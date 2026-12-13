package platform

import (
	"context"
	"runtime"
)

// Capabilities 是当前进程可用的平台能力。
type Capabilities struct {
	OS       string
	Arch     string
	Admin    bool
	Features []string
}

// Paths 是平台默认路径。
type Paths struct {
	ConfigFile string
	DBPath     string
	Socket     string
	LogDir     string
}

// Service 抽象 Linux systemd / Windows Service / Android 生命周期。
type Service interface {
	// Run 执行 serve；由平台负责信号/服务控制/生命周期。
	Run(ctx context.Context, serve func(context.Context) error) error
}

// Detect 返回编译/运行平台信息。Admin 在 W-02 恒为 false。
// TODO(W-14): 通过平台 API 检测 CAP_NET_ADMIN / 管理员 / VpnService。
func Detect() Capabilities {
	return Capabilities{OS: runtime.GOOS, Arch: runtime.GOARCH, Features: platformFeatures()}
}

// DefaultPaths 返回平台默认路径；可用环境变量/flag 覆盖。
func DefaultPaths() Paths { return defaultPaths() }
