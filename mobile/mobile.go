package mobile

import (
	"errors"

	"github.com/medivhc/cake-control/internal/version"
)

// Version 返回构建版本。
func Version() string { return version.Version }

// Start 在 VpnService 进程内启动控制面（DBPath 由应用私有目录注入）。
//
// TODO(W-14): 装配 control.New、数据面 FromFD 与 VpnService 生命周期；
// gomobile 只能导出简单类型，因此这里只保留 string/error。
func Start(dbPath string) error {
	if dbPath == "" {
		return errors.New("mobile: dbPath is required")
	}
	return errors.New("mobile: W-14 embedded controller not implemented")
}

// Stop 停止并释放控制面。
func Stop() error { return errors.New("mobile: W-14 embedded controller not implemented") }
