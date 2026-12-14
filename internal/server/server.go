package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/telemetry"
)

// Deps 是 server 的最小依赖；nil 依赖会返回 501/503 而不是 panic。
type Deps struct {
	Version   string
	Commit    string
	Store     store.Store
	Reconcile *reconcile.Reconciler
	Telemetry *telemetry.Collector
}

// Server 是控制面 HTTP 服务。
type Server struct {
	cfg  config.Config
	deps Deps
	mux  *http.ServeMux
}

// New 创建 server 并注册 /v1 路由。
func New(cfg config.Config, deps Deps) *Server {
	s := &Server{cfg: cfg, deps: deps, mux: http.NewServeMux()}
	s.routes()
	return s
}

// Handler 返回可挂到 Unix socket / named pipe / httptest 的 handler。
func (s *Server) Handler() http.Handler { return s.mux }

// Serve 在 listener 上提供服务，ctx 取消时优雅关闭。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.mux, ReadHeaderTimeout: 5 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("server: shutdown: %w", err)
		}
		return <-errCh
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /v1/version", s.handleVersion)
	s.mux.HandleFunc("GET /v1/state", s.handleState)
	s.mux.HandleFunc("GET /v1/links", s.notImplemented)
	s.mux.HandleFunc("GET /v1/policies", s.notImplemented)
	s.mux.HandleFunc("POST /v1/policies", s.notImplemented)
	s.mux.HandleFunc("GET /v1/policies/{id}", s.notImplemented)
	s.mux.HandleFunc("PUT /v1/policies/{id}", s.notImplemented)
	s.mux.HandleFunc("GET /v1/policies/{id}/revisions", s.notImplemented)
	s.mux.HandleFunc("POST /v1/policies/{id}/validate", s.notImplemented)
	s.mux.HandleFunc("POST /v1/policies/{id}/activate", s.notImplemented)
	s.mux.HandleFunc("POST /v1/policies/{id}/rollback", s.notImplemented)
	s.mux.HandleFunc("GET /v1/autorate", s.notImplemented)
	s.mux.HandleFunc("POST /v1/autorate/{link}", s.notImplemented)
	s.mux.HandleFunc("GET /v1/stats", s.notImplemented)
	s.mux.HandleFunc("GET /v1/events", s.notImplemented)
	s.mux.HandleFunc("GET /v1/audit", s.notImplemented)
	s.mux.HandleFunc("POST /v1/db/backup", s.notImplemented)
	s.mux.HandleFunc("POST /v1/dataplanes/{name}/reconnect", s.notImplemented)
	s.mux.HandleFunc("POST /v1/dataplanes/{name}/restart", s.notImplemented)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Reconcile == nil {
		writeProblem(w, http.StatusServiceUnavailable, apiv1.Problem{
			Type: "https://cake-control.local/errors/not-ready", Title: "not ready",
			Status: http.StatusServiceUnavailable, Code: "server.not_ready",
			Detail: "reconciler 尚未接入", Instance: "/v1/readyz",
		})
		return
	}
	st := s.deps.Reconcile.Status()
	if st.State != store.StatusApplied {
		writeProblem(w, http.StatusServiceUnavailable, apiv1.Problem{
			Type: "https://cake-control.local/errors/not-ready", Title: "not ready",
			Status: http.StatusServiceUnavailable, Code: "server.not_ready",
			Detail:   fmt.Sprintf("state=%s applied=%d", st.State, st.AppliedGeneration),
			Instance: "/v1/readyz",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": apiv1.APIVersion,
		"version":    s.deps.Version,
		"commit":     s.deps.Commit,
		"proto":      1,
	})
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	var st reconcile.Status
	if s.deps.Reconcile != nil {
		st = s.deps.Reconcile.Status()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion":         apiv1.APIVersion,
		"generation":         st.Generation,
		"applied_generation": st.AppliedGeneration,
		"status":             st.State,
		"last_error":         st.LastError,
		"requires_restart":   st.RequiresRestart,
	})
}

func (s *Server) notImplemented(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, http.StatusNotImplemented, apiv1.Problem{
		Type:     "https://cake-control.local/errors/not-implemented",
		Title:    "not implemented",
		Status:   http.StatusNotImplemented,
		Code:     "server.not_implemented",
		Detail:   "W-11: endpoint is not implemented yet",
		Instance: r.URL.Path,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, p apiv1.Problem) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}
