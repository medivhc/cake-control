package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

const defaultSSEKeepAlive = 15 * time.Second

// wantsEventStream 决定 GET /v1/events 是否走 SSE：显式 ?stream=1/true，
// 或未显式关闭时 Accept 请求 text/event-stream。?stream=0/false 强制 JSON。
func wantsEventStream(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("stream"))) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

// parseLastEventID 解析 SSE 续传游标（W-22）：优先标准 Last-Event-ID 请求头，
// 缺失时回退到 ?last_event_id= 查询参数。空值表示未提供游标；
// 非负数不合法时返回错误，由调用方在写 SSE 响应头前返回 400。
func parseLastEventID(r *http.Request) (int64, bool, error) {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if raw == "" {
		return 0, false, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		return 0, false, fmt.Errorf("invalid Last-Event-ID %q: must be a non-negative integer", raw)
	}
	return id, true, nil
}

// listEventsAfter 读取游标之后的持久化事件（按 id 升序）。SQLite 通过可选
// EventResumer 直接查询；其他 Store 回退到 ListEvents 并过滤 id > afterID。
func (s *Server) listEventsAfter(ctx context.Context, afterID int64, limit int) ([]store.Event, error) {
	if resumer, ok := s.deps.Store.(store.EventResumer); ok {
		return resumer.ListEventsAfter(ctx, afterID, limit)
	}
	recent, err := s.deps.Store.ListEvents(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]store.Event, 0, len(recent))
	for i := len(recent) - 1; i >= 0; i-- {
		if recent[i].ID > afterID {
			out = append(out, recent[i])
		}
	}
	return out, nil
}

// handleEventsStream 实现 DESIGN §10.2 的 SSE 事件流：
//   - 无游标时按时间顺序回放最近 limit 条持久化事件（默认 100，上限 1000）；
//   - 携带 Last-Event-ID（或 ?last_event_id=）时只回放 id > 游标的持久化事件，
//     按 id 升序、最多 limit 条（W-22 断点续传）；
//   - 随后转发事件总线上的实时事件（慢订阅者按事件总线语义丢弃，不阻塞 apply）；
//   - 每 15s 发送 ": keep-alive" 注释心跳；客户端断开或事件总线关闭时结束。
//
// SSE data 使用与 GET /v1/events 相同的事件 JSON 形状；持久化事件带 id，
// 实时总线事件没有持久化 ID（ID=0，不输出 id 字段）。
func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeProblem(w, http.StatusServiceUnavailable, unavailableProblem(r, "store is not wired"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProblem(w, http.StatusInternalServerError, apiv1.Problem{
			Type: "https://cake-control.local/errors/streaming-unsupported", Title: "streaming unsupported",
			Status: http.StatusInternalServerError, Code: "server.streaming_unsupported",
			Detail: "response writer does not support flushing", Instance: r.URL.Path,
		})
		return
	}
	afterID, hasCursor, err := parseLastEventID(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, apiv1.Problem{
			Type: "https://cake-control.local/errors/invalid-last-event-id", Title: "invalid Last-Event-ID",
			Status: http.StatusBadRequest, Code: "events.invalid_last_event_id",
			Detail: err.Error(), Instance: r.URL.Path,
		})
		return
	}

	// 先订阅再回放，避免回放查询与实时订阅之间的丢事件窗口。
	var live <-chan event.Event
	if s.deps.Events != nil {
		live = s.deps.Events.Subscribe(64)
		defer s.deps.Events.Unsubscribe(live)
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	var events []store.Event
	if hasCursor {
		events, err = s.listEventsAfter(r.Context(), afterID, limit)
	} else {
		events, err = s.deps.Store.ListEvents(r.Context(), limit)
	}
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, problemFor(r, err))
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	if hasCursor {
		// listEventsAfter 已按 id 升序。
		for i := range events {
			if err := writeSSEEvent(w, flusher, events[i]); err != nil {
				return
			}
		}
	} else {
		// ListEvents 返回最新在前；SSE 回放按时间正序（旧→新）。
		for i := len(events) - 1; i >= 0; i-- {
			if err := writeSSEEvent(w, flusher, events[i]); err != nil {
				return
			}
		}
	}

	keepAlive := s.deps.SSEKeepAlive
	if keepAlive <= 0 {
		keepAlive = defaultSSEKeepAlive
	}
	ticker := time.NewTicker(keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-live:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, flusher, eventFromBus(e)); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, e store.Event) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if e.ID > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\n", e.ID); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// eventFromBus 把进程内事件映射为 /v1/events 的事件形状；代际写入 DetailJSON。
func eventFromBus(e event.Event) store.Event {
	detail := "{}"
	if e.Generation != 0 {
		if b, err := json.Marshal(map[string]uint64{"generation": e.Generation}); err == nil {
			detail = string(b)
		}
	}
	return store.Event{
		At: e.At, Severity: e.Severity, Code: e.Kind, Message: e.Message,
		LinkID: e.Link, DetailJSON: detail,
	}
}
