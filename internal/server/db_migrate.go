package server

import (
	"errors"
	"net/http"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/store"
)

// handleMigrate 在线执行嵌入的前向迁移（W-21）。SQLite 存储通过可选
// MigrationReporter 返回精确的本次应用计数；其他 Store 回退到 Migrate。
// 迁移完成后再用 ReadyChecker 确认迁移完整/可写，避免在 schema 不匹配时
// 伪造成功。
func (s *Server) handleMigrate(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	ctx := r.Context()
	var report store.MigrationReport
	reported := false
	if reporter, ok := s.deps.Store.(store.MigrationReporter); ok {
		rep, err := reporter.MigrateWithReport(ctx)
		if err != nil {
			s.writeMigrateError(w, r, err)
			return
		}
		report = rep
		reported = true
	} else if err := s.deps.Store.Migrate(ctx); err != nil {
		s.writeMigrateError(w, r, err)
		return
	}
	if checker, ok := s.deps.Store.(store.ReadyChecker); ok {
		ready, err := checker.CheckReady(ctx)
		if err != nil || !ready.Migrated {
			if err == nil {
				err = errors.New("store: migrations incomplete after migrate")
			}
			s.writeMigrateError(w, r, err)
			return
		}
		report.SchemaVersion = ready.SchemaVersion
		report.ExpectedSchemaVersion = ready.ExpectedSchemaVersion
	}
	if !reported {
		report.Migrations = 0
		report.AppliedMigrations = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"schema_version":          report.SchemaVersion,
		"expected_schema_version": report.ExpectedSchemaVersion,
		"migrations":              report.Migrations,
		"applied_migrations":      report.AppliedMigrations,
	})
}

func (s *Server) writeMigrateError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrReadOnly) {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	writeProblem(w, http.StatusInternalServerError, apiv1.Problem{
		Type: "https://cake-control.local/errors/migration-failed", Title: "migration failed",
		Status: http.StatusInternalServerError, Code: "db.migrate_failed",
		Detail: err.Error(), Instance: r.URL.Path,
	})
}
