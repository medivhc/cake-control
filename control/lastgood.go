package control

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/store"
)

// lastGoodApplied 在 reconcile 成功并持久化后原子写入 last_good.json。
// 写入失败不回滚已生效的数据面配置，但记录事件供诊断。
func (c *Controller) lastGoodApplied(plan reconcile.Plan) {
	if c.readOnly || c.dbPath == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	active, err := c.store.Active(ctx)
	if err != nil {
		return
	}
	configs := make(map[string]dataplane.Config, len(plan.Calls))
	for _, call := range plan.Calls {
		key := call.Plane.Name() + "/" + call.Request.Config.Link
		configs[key] = call.Request.Config
	}
	at := c.clock.Now()
	if at.IsZero() {
		at = time.Now()
	}
	lg := store.LastGood{
		Generation: plan.Generation,
		Hash:       plan.Hash,
		PolicyID:   active.PolicyID,
		Revision:   active.Revision,
		CompiledAt: at,
		Configs:    configs,
	}
	if err := store.WriteLastGood(c.dbPath, lg); err != nil {
		c.recordMaintenanceEvent(ctx, "warn", "last_good.write_failed", "last_good write failed",
			map[string]any{"error": err.Error()})
	}
}

// updateLastGoodConfig 在 autorate rate-only apply 成功后更新快照中的配置。
func (c *Controller) updateLastGoodConfig(plane string, cfg dataplane.Config) {
	if c.readOnly || c.dbPath == "" {
		return
	}
	lg, err := store.ReadLastGood(c.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		return
	}
	if lg.Configs == nil {
		lg.Configs = make(map[string]dataplane.Config)
	}
	lg.Configs[plane+"/"+cfg.Link] = cfg
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := store.WriteLastGood(c.dbPath, lg); err != nil {
		c.recordMaintenanceEvent(ctx, "warn", "last_good.write_failed", "last_good write failed",
			map[string]any{"error": err.Error()})
	}
}

// DegradedReadonly 表示控制器是否处于 last_good 只读降级模式。
func (c *Controller) DegradedReadonly() bool { return c.readOnly }
