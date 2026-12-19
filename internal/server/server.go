package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/config"
	dpreg "github.com/medivhc/cake-control/internal/dataplane"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/policy"
	"github.com/medivhc/cake-control/internal/reconcile"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/telemetry"
)

// Activator 由 control.Controller 实现；server 不直接依赖具体控制库。
type Activator interface {
	ActivatePolicy(ctx context.Context, id string, rev int64) (apiv1.ApplyResult, error)
	RollbackPolicy(ctx context.Context, id string) (apiv1.ApplyResult, error)
}

// AutorateSetter 是可选的控制面 autorate 切换接口（由 control.Controller 实现）。
// 单独拆出接口以保持现有 Activator 测试替身兼容。
type AutorateSetter interface {
	SetAutorate(link, mode string) error
}

// Deps 是 server 的最小依赖；nil 依赖返回 503 或明确的 409，而不是 panic/501。
type Deps struct {
	Version   string
	Commit    string
	Store     store.Store
	Reconcile *reconcile.Reconciler
	Telemetry *telemetry.Collector
	Registry  *dpreg.Registry
	Activator Activator
	Autorate  AutorateSetter
	// Events 是进程内事件总线；GET /v1/events?stream=1 用它推送实时事件。
	// nil 时 SSE 仍可回放持久化事件，只是不再收到实时推送。
	Events *event.Bus
	// SSEKeepAlive 覆盖 SSE 心跳间隔（默认 15s）；<=0 使用默认值。
	SSEKeepAlive time.Duration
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
// 外层中间件记录 API 请求计数；认证仍由传输层/Listen 负责。
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		s.mux.ServeHTTP(rec, r)
		if s.deps.Telemetry != nil {
			s.deps.Telemetry.RecordAPIRequest(r.Method, rec.status)
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap 让 http.ResponseController 能访问底层 ResponseWriter（Flush/Hijack）。
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Flush 透传 http.Flusher，供 SSE 流式响应使用。
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Serve 在 listener 上提供服务，ctx 取消时优雅关闭。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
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
	s.mux.HandleFunc("GET /v1/links", s.handleLinks)
	s.mux.HandleFunc("GET /v1/policies", s.handleListPolicies)
	s.mux.HandleFunc("POST /v1/policies", s.handleCreatePolicy)
	s.mux.HandleFunc("GET /v1/policies/{id}", s.handleGetPolicy)
	s.mux.HandleFunc("PUT /v1/policies/{id}", s.handlePutPolicy)
	s.mux.HandleFunc("GET /v1/policies/{id}/revisions", s.handleListRevisions)
	s.mux.HandleFunc("POST /v1/policies/{id}/validate", s.handleValidatePolicy)
	s.mux.HandleFunc("POST /v1/policies/{id}/activate", s.handleActivatePolicy)
	s.mux.HandleFunc("POST /v1/policies/{id}/rollback", s.handleRollbackPolicy)
	s.mux.HandleFunc("GET /v1/autorate", s.handleAutorateList)
	s.mux.HandleFunc("POST /v1/autorate/{link}", s.handleAutorateSet)
	s.mux.HandleFunc("GET /v1/stats", s.handleStats)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /v1/metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /v1/events", s.handleEvents)
	s.mux.HandleFunc("GET /v1/audit", s.handleAudit)
	s.mux.HandleFunc("POST /v1/db/backup", s.handleBackup)
	s.mux.HandleFunc("POST /v1/db/verify", s.handleVerifyBackup)
	s.mux.HandleFunc("POST /v1/db/migrate", s.handleMigrate)
	s.mux.HandleFunc("POST /v1/dataplanes/{name}/reconnect", s.handleReconnect)
	s.mux.HandleFunc("POST /v1/dataplanes/{name}/restart", s.handleRestart)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// autorateFailureReporter 是 control.Controller 的可选 autorate 健康探针。
type autorateFailureReporter interface {
	AutorateConsecutiveFailures() map[string]int
}

func (s *Server) readyProblem(w http.ResponseWriter, detail string) {
	writeProblem(w, http.StatusServiceUnavailable, apiv1.Problem{
		Type: "https://cake-control.local/errors/not-ready", Title: "not ready",
		Status: http.StatusServiceUnavailable, Code: "server.not_ready",
		Detail: detail, Instance: "/v1/readyz",
	})
}

// handleReadyz 执行 DESIGN §11.2 的联合健康检查：reconcile applied、DB 可写、
// 迁移完整、active policy 可重新编译、至少一个数据面在线（可配置关闭）以及
// autorate 无连续 apply 失败。返回 503 时 detail 列出第一个失败原因。
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.deps.Reconcile == nil {
		s.readyProblem(w, "reconciler 尚未接入")
		return
	}
	st := s.deps.Reconcile.Status()
	if st.State != store.StatusApplied {
		s.readyProblem(w, fmt.Sprintf("state=%s applied=%d", st.State, st.AppliedGeneration))
		return
	}
	if s.deps.Store == nil {
		s.readyProblem(w, "store is not wired")
		return
	}
	checker, ok := s.deps.Store.(store.ReadyChecker)
	if !ok {
		s.readyProblem(w, "store 不支持就绪探测")
		return
	}
	checkCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	readiness, err := checker.CheckReady(checkCtx)
	cancel()
	if err != nil {
		s.readyProblem(w, fmt.Sprintf("db not ready: %v", err))
		return
	}
	if !readiness.Migrated || !readiness.Writable {
		s.readyProblem(w, fmt.Sprintf("db not ready: writable=%t migrated=%t schema=%d/%d",
			readiness.Writable, readiness.Migrated, readiness.SchemaVersion, readiness.ExpectedSchemaVersion))
		return
	}

	active, err := s.deps.Store.Active(r.Context())
	if err != nil {
		s.readyProblem(w, fmt.Sprintf("active policy unavailable: %v", err))
		return
	}
	if active.PolicyID == "" || active.Revision <= 0 {
		s.readyProblem(w, "active policy missing")
		return
	}
	doc, err := s.deps.Store.GetRevision(r.Context(), active.PolicyID, active.Revision)
	if err != nil {
		s.readyProblem(w, fmt.Sprintf("active policy unreadable: %v", err))
		return
	}
	_, diags := policy.Compile(doc, s.compileCapabilities(r.Context()))
	for _, d := range diags {
		if d.Severity == "error" {
			s.readyProblem(w, fmt.Sprintf("active policy compile failed: %s: %s (revision %d)",
				d.Code, d.Message, active.Revision))
			return
		}
	}

	if s.cfg.RequireDataPlane {
		if s.deps.Registry == nil {
			s.readyProblem(w, "dataplane registry is not wired")
			return
		}
		planes := s.deps.Registry.List()
		if len(planes) == 0 {
			s.readyProblem(w, "no dataplane registered")
			return
		}
		online := 0
		nerrs := make([]string, 0, len(planes))
		for _, dp := range planes {
			snapCtx, cancel := context.WithTimeout(r.Context(), time.Second)
			snap, snapErr := dp.Snapshot(snapCtx)
			cancel()
			if snapErr == nil && snap.Health != dataplane.HealthUnavailable {
				online++
				continue
			}
			reason := string(snap.Health)
			if snapErr != nil {
				reason = snapErr.Error()
			} else if reason == "" {
				reason = "no health reported"
			}
			nerrs = append(nerrs, dp.Name()+": "+reason)
		}
		if online == 0 {
			sort.Strings(nerrs)
			s.readyProblem(w, "no dataplane online: "+strings.Join(nerrs, "; "))
			return
		}
	}

	if reporter, ok := s.deps.Autorate.(autorateFailureReporter); ok {
		failures := reporter.AutorateConsecutiveFailures()
		if len(failures) > 0 {
			links := make([]string, 0, len(failures))
			for link := range failures {
				links = append(links, link)
			}
			sort.Strings(links)
			parts := make([]string, 0, len(links))
			for _, link := range links {
				parts = append(parts, fmt.Sprintf("%s=%d", link, failures[link]))
			}
			s.readyProblem(w, "autorate consecutive apply failures: "+strings.Join(parts, ", "))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": apiv1.APIVersion,
		"version":    s.deps.Version,
		"commit":     s.deps.Commit,
		"proto":      dataplane.ProtoVersion,
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"apiVersion":         apiv1.APIVersion,
		"generation":         0,
		"applied_generation": 0,
		"status":             string(store.StatusPending),
	}
	if s.deps.Reconcile != nil {
		st := s.deps.Reconcile.Status()
		resp["generation"] = st.Generation
		resp["applied_generation"] = st.AppliedGeneration
		resp["status"] = string(st.State)
		resp["last_error"] = st.LastError
		resp["requires_restart"] = st.RequiresRestart
	}
	if s.deps.Store != nil {
		if active, err := s.deps.Store.Active(r.Context()); err == nil {
			resp["policy_id"] = active.PolicyID
			resp["revision"] = active.Revision
			resp["desired_hash"] = active.DesiredHash
			resp["applied_hash"] = active.AppliedHash
			resp["state_updated_at"] = active.UpdatedAt
		}
	}
	resp["capabilities"] = s.capabilities(r.Context())
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLinks(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"apiVersion": apiv1.APIVersion, "links": []any{}}
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	active, err := s.deps.Store.Active(r.Context())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}
	if err == nil {
		doc, getErr := s.deps.Store.GetRevision(r.Context(), active.PolicyID, active.Revision)
		if getErr != nil {
			writeProblem(w, http.StatusInternalServerError, problemFor(r, getErr))
			return
		}
		resp["links"] = doc.Links
		resp["policy_id"] = active.PolicyID
		resp["revision"] = active.Revision
	}
	resp["capabilities"] = s.capabilities(r.Context())
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListPolicies(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	list, err := s.deps.Store.ListPolicies(r.Context(), false)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		out = append(out, map[string]any{
			"id": p.ID, "name": p.Name, "priority": p.Priority, "enabled": p.Enabled,
			"latest_revision": p.LatestRevision, "created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": apiv1.APIVersion, "policies": out})
}

func (s *Server) handleCreatePolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	doc, err := apiv1.DecodeDocument(body)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	diags, ok := s.validateDocument(r, doc)
	if !ok {
		writeDiagnostics(w, r, http.StatusUnprocessableEntity, diags)
		return
	}
	rev, err := s.deps.Store.SaveRevision(r.Context(), doc, actor(r))
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusCreated, apiv1.ApplyResult{
		APIVersion: apiv1.APIVersion, ID: rev.PolicyID, Revision: rev.Revision,
		Hash: rev.Hash, Diagnostics: diags,
	})
}

func (s *Server) handleGetPolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	id := r.PathValue("id")
	rec, err := s.deps.Store.GetPolicy(r.Context(), id)
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	doc, err := s.deps.Store.GetRevision(r.Context(), id, rec.LatestRevision)
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handlePutPolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	id := r.PathValue("id")
	rec, err := s.deps.Store.GetPolicy(r.Context(), id)
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	if match := r.Header.Get("If-Match"); match != "" {
		want := strings.Trim(match, `"`)
		if want != strconv.FormatInt(rec.LatestRevision, 10) {
			writeProblem(w, http.StatusConflict, apiv1.Problem{
				Type: "https://cake-control.local/errors/conflict", Title: "conflict",
				Status: http.StatusConflict, Code: "policy.revision_conflict",
				Detail:   fmt.Sprintf("latest revision is %d, If-Match is %q", rec.LatestRevision, match),
				Instance: r.URL.Path,
			})
			return
		}
	}
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	doc, err := apiv1.DecodeDocument(body)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	if doc.ID != id {
		writeProblem(w, http.StatusBadRequest, apiv1.Problem{
			Type: "https://cake-control.local/errors/invalid-policy", Title: "invalid policy",
			Status: http.StatusBadRequest, Code: "policy.id_mismatch",
			Detail: fmt.Sprintf("body id %q != path id %q", doc.ID, id), Instance: r.URL.Path,
		})
		return
	}
	diags, ok := s.validateDocument(r, doc)
	if !ok {
		writeDiagnostics(w, r, http.StatusUnprocessableEntity, diags)
		return
	}
	rev, err := s.deps.Store.SaveRevision(r.Context(), doc, actor(r))
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusOK, apiv1.ApplyResult{
		APIVersion: apiv1.APIVersion, ID: rev.PolicyID, Revision: rev.Revision,
		Hash: rev.Hash, Diagnostics: diags,
	})
}

func (s *Server) handleListRevisions(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	revs, err := s.deps.Store.ListRevisions(r.Context(), r.PathValue("id"))
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	out := make([]map[string]any, 0, len(revs))
	for _, rev := range revs {
		out = append(out, map[string]any{
			"revision": rev.Revision, "hash": rev.Hash, "created_by": rev.CreatedBy, "created_at": rev.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": apiv1.APIVersion, "revisions": out})
}

func (s *Server) handleValidatePolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	id := r.PathValue("id")
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	var doc policy.Document
	if len(bytes.TrimSpace(body)) == 0 {
		doc, err = s.latestDocument(r.Context(), id)
	} else {
		var req struct {
			Revision int64 `json:"revision"`
		}
		if json.Unmarshal(body, &req) == nil && req.Revision > 0 && !bytes.Contains(body, []byte(`"links"`)) {
			doc, err = s.deps.Store.GetRevision(r.Context(), id, req.Revision)
		} else {
			doc, err = apiv1.DecodeDocument(body)
		}
	}
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	diags, valid := s.validateDocument(r, doc)
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": apiv1.APIVersion, "id": doc.ID, "valid": valid, "diagnostics": diags,
	})
}

func (s *Server) handleActivatePolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	id := r.PathValue("id")
	var req struct {
		Revision int64 `json:"revision"`
	}
	if body, err := readLimited(r); err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	} else if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeProblem(w, http.StatusBadRequest, problemFor(r, err))
			return
		}
	}
	if req.Revision == 0 {
		rec, err := s.deps.Store.GetPolicy(r.Context(), id)
		if err != nil {
			writeProblem(w, statusForStore(err), problemFor(r, err))
			return
		}
		req.Revision = rec.LatestRevision
	}
	if err := s.checkIfMatch(r, req.Revision); err != nil {
		writeProblem(w, http.StatusConflict, problemFor(r, err))
		return
	}

	if s.deps.Activator != nil {
		res, err := s.deps.Activator.ActivatePolicy(r.Context(), id, req.Revision)
		if err != nil {
			writeActivationError(w, r, res, err)
			return
		}
		writeJSON(w, http.StatusAccepted, res)
		return
	}
	gen, err := s.deps.Store.Activate(r.Context(), id, req.Revision, actor(r))
	if err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusAccepted, apiv1.ApplyResult{
		APIVersion: apiv1.APIVersion, ID: id, Revision: req.Revision,
		Generation: uint64(gen), Status: string(store.StatusPending),
		Warnings: []string{"activator is not wired; generation is pending until reconcile runs"},
	})
}

func (s *Server) handleRollbackPolicy(w http.ResponseWriter, r *http.Request) {
	if s.deps.Activator == nil {
		writeProblem(w, http.StatusConflict, apiv1.Problem{
			Type: "https://cake-control.local/errors/not-available", Title: "not available",
			Status: http.StatusConflict, Code: "policy.rollback_unavailable",
			Detail: "rollback requires the control controller", Instance: r.URL.Path,
		})
		return
	}
	res, err := s.deps.Activator.RollbackPolicy(r.Context(), r.PathValue("id"))
	if err != nil {
		writeActivationError(w, r, res, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// autorateView 是 GET /v1/autorate 的单链路响应项。
// rtt_source=sojourn 明确表示当前延迟信号是 CAKE enqueue→dequeue 代理，
// 不是端到端 TCP RTT（DESIGN §7.1）。
type autorateView struct {
	LinkID      string    `json:"link_id"`
	Tin         int       `json:"tin"`
	Mode        string    `json:"mode"`
	State       string    `json:"state"`
	RateBps     uint64    `json:"rate_bps"`
	MinBps      uint64    `json:"min_bps"`
	MaxBps      uint64    `json:"max_bps"`
	PeakBps     uint64    `json:"peak_bps"`
	BaseDelayNS int64     `json:"base_delay_ns"`
	PeakDelayNS int64     `json:"peak_delay_ns"`
	TargetNS    int64     `json:"target_ns"`
	IntervalNS  int64     `json:"interval_ns"`
	RTTSource   string    `json:"rtt_source"`
	LastChange  time.Time `json:"last_change"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (s *Server) handleAutorateList(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	list, err := s.deps.Store.ListAutorate(r.Context())
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}
	views := make([]autorateView, 0, len(list))
	for _, st := range list {
		views = append(views, autorateView{
			LinkID: st.LinkID, Tin: st.Tin, Mode: st.Mode, State: st.State,
			RateBps: st.RateBps, MinBps: st.MinBps, MaxBps: st.MaxBps, PeakBps: st.PeakBps,
			BaseDelayNS: st.BaseDelayNS, PeakDelayNS: st.PeakDelayNS,
			TargetNS: st.TargetNS, IntervalNS: st.IntervalNS,
			RTTSource: "sojourn", LastChange: st.LastChange, UpdatedAt: st.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": apiv1.APIVersion, "links": views, "rtt_source": "sojourn",
	})
}

func (s *Server) handleAutorateSet(w http.ResponseWriter, r *http.Request) {
	if s.deps.Autorate == nil {
		// 控制器未接线时明确拒绝，不返回 501 或假成功。
		writeProblem(w, http.StatusConflict, apiv1.Problem{
			Type: "https://cake-control.local/errors/not-available", Title: "not available",
			Status: http.StatusConflict, Code: "autorate.not_implemented",
			Detail:   "autorate controller is not wired; GET /v1/autorate exposes persisted state",
			Instance: r.URL.Path,
		})
		return
	}
	link := r.PathValue("link")
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	switch req.Mode {
	case "off", "cake-ingress", "codel", "hybrid":
	default:
		writeProblem(w, http.StatusBadRequest, apiv1.Problem{
			Type: "https://cake-control.local/errors/invalid-request", Title: "invalid request",
			Status: http.StatusBadRequest, Code: "autorate.invalid_mode",
			Detail:   fmt.Sprintf("unknown mode %q; want off|cake-ingress|codel|hybrid", req.Mode),
			Instance: r.URL.Path,
		})
		return
	}
	if err := s.deps.Autorate.SetAutorate(link, req.Mode); err != nil {
		if errors.Is(err, store.ErrReadOnly) {
			writeProblem(w, statusForStore(err), problemFor(r, err))
			return
		}
		if errors.Is(err, autorate.ErrUnknownLink) {
			writeProblem(w, http.StatusNotFound, apiv1.Problem{
				Type: "https://cake-control.local/errors/not-found", Title: "not found",
				Status: http.StatusNotFound, Code: "autorate.unknown_link",
				Detail: err.Error(), Instance: r.URL.Path,
			})
			return
		}
		writeProblem(w, http.StatusInternalServerError, apiv1.Problem{
			Type: "https://cake-control.local/errors/autorate-set-failed", Title: "autorate set failed",
			Status: http.StatusInternalServerError, Code: "autorate.set_failed",
			Detail: err.Error(), Instance: r.URL.Path,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": apiv1.APIVersion, "link": link, "mode": req.Mode,
		"rtt_source": "sojourn",
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if s.deps.Telemetry == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "telemetry is not wired"))
		return
	}
	q := r.URL.Query().Get("window")
	var window time.Duration
	if q != "" {
		d, err := time.ParseDuration(q)
		if err != nil || d <= 0 {
			writeProblem(w, http.StatusBadRequest, apiv1.Problem{
				Type: "https://cake-control.local/errors/invalid-request", Title: "invalid request",
				Status: http.StatusBadRequest, Code: "stats.invalid_window",
				Detail:   fmt.Sprintf("window must be a positive duration, got %q", q),
				Instance: r.URL.Path,
			})
			return
		}
		window = d
	}
	snap, ok := s.deps.Telemetry.Latest()
	rollups := s.deps.Telemetry.Rollups()
	if window > 0 {
		rollups = s.deps.Telemetry.RollupsWindow(window)
	}
	resp := map[string]any{
		"apiVersion":  apiv1.APIVersion,
		"available":   ok,
		"snapshot":    snap,
		"rollups":     rollups,
		"history":     len(s.deps.Telemetry.History()),
		"event_count": s.deps.Telemetry.EventCounts(),
	}
	if window > 0 {
		resp["window"] = q
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleMetrics 暴露 Prometheus 文本指标（DESIGN §11.1）。
func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	tm := s.deps.Telemetry
	if tm == nil {
		tm = telemetry.New()
	}
	if s.cfg.DBPath != "" {
		tm.SetDBPath(s.cfg.DBPath)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	tm.Prometheus(w, s.deps.Version, s.deps.Commit)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if wantsEventStream(r) {
		s.handleEventsStream(w, r)
		return
	}
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.deps.Store.ListEvents(r.Context(), limit)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": apiv1.APIVersion, "events": events})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	q := r.URL.Query()
	filter := store.AuditFilter{
		Actor: q.Get("actor"), Action: q.Get("action"),
		ObjectType: q.Get("object_type"), ObjectID: q.Get("object_id"),
	}
	filter.Limit, _ = strconv.Atoi(q.Get("limit"))
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, problemFor(r, err))
			return
		}
		filter.Since = t
	}
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, problemFor(r, err))
			return
		}
		filter.Until = t
	}
	entries, err := s.deps.Store.Audit(r.Context(), filter)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": apiv1.APIVersion, "audit": entries})
}

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeProblem(w, http.StatusBadRequest, problemFor(r, err))
			return
		}
	}
	dst := req.Path
	if dst == "" {
		if s.cfg.DBPath == "" {
			writeProblem(w, http.StatusBadRequest, apiv1.Problem{
				Type: "https://cake-control.local/errors/invalid-request", Title: "invalid request",
				Status: http.StatusBadRequest, Code: "backup.path_required",
				Detail: "provide {\"path\": ...} or configure db_path", Instance: r.URL.Path,
			})
			return
		}
		dst = fmt.Sprintf("%s.backup-%d", s.cfg.DBPath, time.Now().Unix())
	}
	if err := s.deps.Store.Backup(r.Context(), dst); err != nil {
		writeProblem(w, statusForStore(err), problemFor(r, err))
		return
	}
	info, err := store.VerifyBackup(r.Context(), dst)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, apiv1.Problem{
			Type: "https://cake-control.local/errors/backup-failed", Title: "backup verification failed",
			Status: http.StatusInternalServerError, Code: "backup.verify_failed",
			Detail: err.Error(), Instance: r.URL.Path,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": dst, "schema_version": info.SchemaVersion,
		"migrations": info.Migrations, "size_bytes": info.SizeBytes, "sha256": info.SHA256,
	})
}

// handleVerifyBackup 只读校验备份文件（integrity_check + 迁移 checksum），
// 供恢复流程在替换 DB 前确认备份可用。
func (s *Server) handleVerifyBackup(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, problemFor(r, err))
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		writeProblem(w, http.StatusBadRequest, apiv1.Problem{
			Type: "https://cake-control.local/errors/invalid-request", Title: "invalid request",
			Status: http.StatusBadRequest, Code: "backup.path_required",
			Detail: "provide {\"path\": ...} pointing to a cake-control backup", Instance: r.URL.Path,
		})
		return
	}
	info, err := store.VerifyBackup(r.Context(), req.Path)
	if err != nil {
		writeProblem(w, http.StatusUnprocessableEntity, apiv1.Problem{
			Type: "https://cake-control.local/errors/backup-invalid", Title: "invalid backup",
			Status: http.StatusUnprocessableEntity, Code: "backup.invalid",
			Detail: err.Error(), Instance: r.URL.Path,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": info.Path, "schema_version": info.SchemaVersion,
		"migrations": info.Migrations, "size_bytes": info.SizeBytes, "sha256": info.SHA256,
	})
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	if s.deps.Registry == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "dataplane registry is not wired"))
		return
	}
	name := r.PathValue("name")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	caps, err := s.deps.Registry.Reconnect(ctx, name)
	if err != nil {
		if errors.Is(err, dpreg.ErrNotFound) {
			writeProblem(w, http.StatusNotFound, apiv1.Problem{
				Type: "https://cake-control.local/errors/not-found", Title: "not found",
				Status: http.StatusNotFound, Code: "dataplane.not_found",
				Detail: name, Instance: r.URL.Path,
			})
			return
		}
		writeProblem(w, http.StatusServiceUnavailable, apiv1.Problem{
			Type: "https://cake-control.local/errors/unavailable", Title: "unavailable",
			Status: http.StatusServiceUnavailable, Code: "dataplane.unavailable",
			Detail: err.Error(), Instance: r.URL.Path,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": apiv1.APIVersion, "capabilities": caps})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	// DESIGN §6.6：控制面不自动重启数据面，避免无提示中断。
	writeProblem(w, http.StatusConflict, apiv1.Problem{
		Type: "https://cake-control.local/errors/not-available", Title: "not available",
		Status: http.StatusConflict, Code: "dataplane.restart_requires_operator",
		Detail:   "restart is performed by the platform service (W-14); use the explicit service command",
		Instance: r.URL.Path,
	})
}

func (s *Server) latestDocument(ctx context.Context, id string) (policy.Document, error) {
	rec, err := s.deps.Store.GetPolicy(ctx, id)
	if err != nil {
		return policy.Document{}, err
	}
	return s.deps.Store.GetRevision(ctx, id, rec.LatestRevision)
}

func (s *Server) validateDocument(r *http.Request, doc policy.Document) ([]apiv1.Diagnostic, bool) {
	caps := s.compileCapabilities(r.Context())
	_, diags := policy.Compile(doc, caps)
	valid := true
	for _, d := range diags {
		if d.Severity == "error" {
			valid = false
		}
	}
	return diags, valid
}

func (s *Server) compileCapabilities(ctx context.Context) apiv1.Capabilities {
	caps := s.capabilities(ctx)
	if c, ok := caps["tuncake"]; ok {
		return c
	}
	for _, c := range caps {
		return c
	}
	return apiv1.Capabilities{}
}

func (s *Server) capabilities(ctx context.Context) map[string]apiv1.Capabilities {
	out := make(map[string]apiv1.Capabilities)
	if s.deps.Registry == nil {
		return out
	}
	for _, dp := range s.deps.Registry.List() {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		caps, err := dp.Capabilities(callCtx)
		cancel()
		if err == nil {
			out[dp.Name()] = caps
		}
	}
	return out
}

func (s *Server) checkIfMatch(r *http.Request, rev int64) error {
	match := r.Header.Get("If-Match")
	if match == "" || s.deps.Store == nil {
		return nil
	}
	active, err := s.deps.Store.Active(r.Context())
	if err != nil {
		return err
	}
	want := strings.Trim(match, `"`)
	if want != strconv.FormatUint(active.Generation, 10) {
		return fmt.Errorf("generation conflict: active %d, If-Match %q", active.Generation, match)
	}
	return nil
}

func readLimited(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, apiv1.MaxDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(body) > apiv1.MaxDocumentBytes {
		return nil, fmt.Errorf("%w: body exceeds %d bytes", apiv1.ErrDocumentTooLarge, apiv1.MaxDocumentBytes)
	}
	return body, nil
}

func actor(r *http.Request) string {
	if v := r.Header.Get("X-Actor"); v != "" {
		return v
	}
	return "api"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, p apiv1.Problem) {
	p.Status = status
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func writeDiagnostics(w http.ResponseWriter, r *http.Request, status int, diags []apiv1.Diagnostic) {
	first := ""
	if len(diags) > 0 {
		first = diags[0].Message
	}
	writeProblem(w, status, apiv1.Problem{
		Type: "https://cake-control.local/errors/invalid-policy", Title: "invalid policy",
		Status: status, Code: "policy.invalid", Detail: first,
		Instance: r.URL.Path, Diagnostics: diags,
	})
}

func writeActivationError(w http.ResponseWriter, r *http.Request, res apiv1.ApplyResult, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrStaleGeneration), errors.Is(err, dataplane.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, dataplane.ErrUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, dataplane.ErrRejected), errors.Is(err, dataplane.ErrRequiresRestart):
		status = http.StatusUnprocessableEntity
	case hasErrorDiagnostic(res.Diagnostics):
		status = http.StatusUnprocessableEntity
	}
	p := apiv1.Problem{
		Type: "https://cake-control.local/errors/apply-failed", Title: "apply failed",
		Status: status, Code: "dataplane.apply_failed", Detail: err.Error(),
		Instance: r.URL.Path, Diagnostics: res.Diagnostics,
	}
	if status == http.StatusUnprocessableEntity && hasErrorDiagnostic(res.Diagnostics) {
		p.Type = "https://cake-control.local/errors/invalid-policy"
		p.Title = "invalid policy"
		p.Code = "policy.invalid"
	}
	writeProblem(w, status, p)
}

func statusForStore(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrStaleGeneration):
		return http.StatusConflict
	case errors.Is(err, store.ErrReadOnly):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func problemFor(r *http.Request, err error) apiv1.Problem {
	status := statusForStore(err)
	code := "server.internal"
	if status == http.StatusNotFound {
		code = "server.not_found"
	} else if status == http.StatusConflict {
		code = "server.conflict"
	} else if errors.Is(err, store.ErrReadOnly) {
		code = "server.degraded_readonly"
	}
	return apiv1.Problem{
		Type:     "https://cake-control.local/errors/" + strings.ReplaceAll(code, ".", "-"),
		Title:    http.StatusText(status),
		Status:   status,
		Code:     code,
		Detail:   err.Error(),
		Instance: r.URL.Path,
	}
}

func unavailableProblem(r *http.Request, detail string) apiv1.Problem {
	return apiv1.Problem{
		Type: "https://cake-control.local/errors/unavailable", Title: "unavailable",
		Status: http.StatusServiceUnavailable, Code: "server.unavailable",
		Detail: detail, Instance: r.URL.Path,
	}
}

func hasErrorDiagnostic(diags []apiv1.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}
