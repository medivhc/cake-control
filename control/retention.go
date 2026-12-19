package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

const (
	retentionInterval = time.Hour
	vacuumInterval    = 7 * 24 * time.Hour
)

// RetentionPolicy 是本地历史数据保留天数；字段 <=0 使用 DESIGN §5.2 默认值。
type RetentionPolicy struct {
	AuditDays     int
	EventsDays    int
	SamplesDays   int
	TelemetryDays int
}

func normalizeRetention(in *RetentionPolicy) RetentionPolicy {
	out := RetentionPolicy{AuditDays: 180, EventsDays: 30, SamplesDays: 7, TelemetryDays: 90}
	if in == nil {
		return out
	}
	if in.AuditDays > 0 {
		out.AuditDays = in.AuditDays
	}
	if in.EventsDays > 0 {
		out.EventsDays = in.EventsDays
	}
	if in.SamplesDays > 0 {
		out.SamplesDays = in.SamplesDays
	}
	if in.TelemetryDays > 0 {
		out.TelemetryDays = in.TelemetryDays
	}
	return out
}

func (c *Controller) startRetention(ctx context.Context) {
	if c.readOnly {
		return
	}
	if _, ok := c.store.(store.RetentionPruner); !ok {
		return
	}
	c.bgMu.Lock()
	if c.retCancel != nil {
		c.bgMu.Unlock()
		return
	}
	retCtx, cancel := context.WithCancel(ctx)
	c.retCancel = cancel
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	c.lastVacuum = now
	c.retWG.Add(1)
	c.bgMu.Unlock()

	// 启动时立即运行一次保留清理（确定性、避免等待首个小时 tick）。
	if _, err := c.pruneOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		c.recordMaintenanceEvent(ctx, "warn", "maintenance.prune_failed", "retention prune failed",
			map[string]any{"error": err.Error()})
	}
	go c.retentionLoop(retCtx)
}

func (c *Controller) retentionLoop(ctx context.Context) {
	defer c.retWG.Done()
	timer := c.clock.NewTimer(retentionInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C():
			if _, err := c.pruneOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				c.recordMaintenanceEvent(ctx, "warn", "maintenance.prune_failed", "retention prune failed",
					map[string]any{"error": err.Error()})
			}
			if err := c.maybeIncrementalVacuum(ctx); err != nil && !errors.Is(err, context.Canceled) {
				c.recordMaintenanceEvent(ctx, "warn", "maintenance.vacuum_failed", "incremental vacuum failed",
					map[string]any{"error": err.Error()})
			}
			timer.Reset(retentionInterval)
		}
	}
}

func (c *Controller) stopRetention() {
	c.bgMu.Lock()
	if c.retCancel != nil {
		c.retCancel()
		c.retCancel = nil
	}
	c.bgMu.Unlock()
	c.retWG.Wait()
}

// pruneOnce 按配置保留天数清理历史表；策略历史永久保留。
func (c *Controller) pruneOnce(ctx context.Context) (store.PruneResult, error) {
	var out store.PruneResult
	pruner, ok := c.store.(store.RetentionPruner)
	if !ok {
		return out, nil
	}
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	p := c.retention
	res, err := pruner.Prune(ctx, now, store.RetentionPolicy{
		AuditDays:     p.AuditDays,
		EventsDays:    p.EventsDays,
		SamplesDays:   p.SamplesDays,
		TelemetryDays: p.TelemetryDays,
	})
	if err != nil {
		return res, err
	}
	if res.Total() > 0 {
		c.recordMaintenanceEvent(ctx, "info", "maintenance.prune", "retention prune completed", map[string]any{
			"audit_log": res.AuditEntries, "events": res.Events,
			"autorate_samples": res.AutorateSamples, "telemetry_rollup": res.TelemetryRollups,
		})
	}
	return res, nil
}

// maybeIncrementalVacuum 每 7 天执行一次 PRAGMA incremental_vacuum。
func (c *Controller) maybeIncrementalVacuum(ctx context.Context) error {
	runner, ok := c.store.(store.VacuumRunner)
	if !ok {
		return nil
	}
	now := c.clock.Now()
	if now.IsZero() {
		now = time.Now()
	}
	c.bgMu.Lock()
	last := c.lastVacuum
	c.bgMu.Unlock()
	if last.IsZero() {
		c.bgMu.Lock()
		c.lastVacuum = now
		c.bgMu.Unlock()
		return nil
	}
	if now.Sub(last) < vacuumInterval {
		return nil
	}
	if err := runner.IncrementalVacuum(ctx); err != nil {
		return err
	}
	c.bgMu.Lock()
	c.lastVacuum = now
	c.bgMu.Unlock()
	return nil
}

func (c *Controller) recordMaintenanceEvent(ctx context.Context, severity, code, message string, detail map[string]any) {
	data, _ := json.Marshal(detail)
	at := c.clock.Now()
	if at.IsZero() {
		at = time.Now()
	}
	_ = c.store.AppendEvent(ctx, store.Event{
		At: at, Severity: severity, Code: code, Message: message, DetailJSON: string(data),
	})
	if c.events != nil {
		c.events.Publish(event.Event{At: at, Kind: code, Severity: severity, Message: message})
	}
}

// LastVacuumAt 返回最近一次成功增量回收时间（测试/诊断用）。
func (c *Controller) LastVacuumAt() time.Time {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	return c.lastVacuum
}

// FormatRetention 返回可读的保留策略摘要。
func (p RetentionPolicy) FormatRetention() string {
	return fmt.Sprintf("audit=%dd events=%dd samples=%dd telemetry=%dd",
		p.AuditDays, p.EventsDays, p.SamplesDays, p.TelemetryDays)
}
