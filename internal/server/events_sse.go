package server

import (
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

// handleEventsStream 实现 DESIGN §10.2 的 SSE 事件流：
//   - 连接建立后先按时间顺序回放最近 limit 条持久化事件（默认 100，上限 1000）；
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

	// 先订阅再回放，避免回放查询与实时订阅之间的丢事件窗口。
	var live <-chan event.Event
	if s.deps.Events != nil {
		live = s.deps.Events.Subscribe(64)
		defer s.deps.Events.Unsubscribe(live)
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.deps.Store.ListEvents(r.Context(), limit)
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

	// ListEvents 返回最新在前；SSE 回放按时间正序（旧→新）。
	for i := len(events) - 1; i >= 0; i-- {
		if err := writeSSEEvent(w, flusher, events[i]); err != nil {
			return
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
