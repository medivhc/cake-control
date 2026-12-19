package mobile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/medivhc/cake-control/control"
	"github.com/medivhc/cake-control/internal/version"
)

// Version 返回构建版本。
func Version() string { return version.Version }

var (
	mu       sync.Mutex
	embedded *control.Controller
)

// Start 在 VpnService 进程内启动控制面（DBPath 由应用私有目录注入）。
//
// gomobile 只能导出简单类型，因此这里只保留 string/error。Android 数据面
// 的 TUN fd/VpnService 绑定仍由宿主适配器通过 dataplane.DataPlane 注入；
// 这里负责嵌入式控制面与 SQLite 生命周期。
func Start(dbPath string) error {
	if strings.TrimSpace(dbPath) == "" {
		return errors.New("mobile: dbPath is required")
	}
	mu.Lock()
	defer mu.Unlock()
	if embedded != nil {
		return errors.New("mobile: controller already started")
	}
	ctrl, err := control.New(control.Options{DBPath: dbPath})
	if err != nil {
		return fmt.Errorf("mobile: init controller: %w", err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = ctrl.Close(closeCtx)
		return fmt.Errorf("mobile: start controller: %w", err)
	}
	embedded = ctrl
	return nil
}

// Stop 停止并释放控制面；未启动时幂等返回 nil。
func Stop() error {
	mu.Lock()
	ctrl := embedded
	embedded = nil
	mu.Unlock()
	if ctrl == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ctrl.Close(ctx); err != nil {
		return fmt.Errorf("mobile: stop controller: %w", err)
	}
	return nil
}
