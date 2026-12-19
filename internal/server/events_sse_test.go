package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/config"
	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

type sseFrame struct {
	id   string
	data string
}

func readSSEFrame(t *testing.T, sc *bufio.Scanner) sseFrame {
	t.Helper()
	var f sseFrame
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == "" {
			if f.data != "" {
				return f
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, _ := strings.Cut(line, ":")
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "id":
			f.id = val
		case "data":
			if f.data != "" {
				f.data += "\n"
			}
			f.data += val
		}
	}
	t.Fatalf("SSE stream ended before frame (data=%q err=%v)", f.data, sc.Err())
	return f
}

func TestEventsSSEStreamReplayFollowAndDisconnect(t *testing.T) {
	bus := event.NewBus()
	s, st := newTestServer(t, Deps{Events: bus})
	base := time.Unix(100, 0).UTC()
	if err := st.AppendEvent(context.Background(), store.Event{At: base, Severity: "info", Code: "first", Message: "one", DetailJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(context.Background(), store.Event{At: base.Add(time.Second), Severity: "warn", Code: "second", Message: "two", DetailJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/v1/events?stream=1&limit=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	first := readSSEFrame(t, sc)
	second := readSSEFrame(t, sc)
	if first.id != "1" || !strings.Contains(first.data, `"Code":"first"`) {
		t.Fatalf("first frame = %+v", first)
	}
	if second.id != "2" || !strings.Contains(second.data, `"Code":"second"`) {
		t.Fatalf("second frame = %+v", second)
	}

	bus.Publish(event.Event{
		At: base.Add(2 * time.Second), Kind: "apply.succeeded", Severity: "info",
		Generation: 3, Link: "wan0", Message: "live",
	})
	live := readSSEFrame(t, sc)
	if live.id != "" {
		t.Fatalf("live event unexpectedly carried id %q", live.id)
	}
	var got store.Event
	if err := json.Unmarshal([]byte(live.data), &got); err != nil {
		t.Fatalf("live data = %q: %v", live.data, err)
	}
	if got.Code != "apply.succeeded" || got.Message != "live" || got.LinkID != "wan0" || got.ID != 0 {
		t.Fatalf("live event = %+v", got)
	}
	if got.DetailJSON != `{"generation":3}` {
		t.Fatalf("live DetailJSON = %q", got.DetailJSON)
	}

	cancel()
	_ = resp.Body.Close()
}

func TestEventsSSEAcceptHeaderAndForceJSON(t *testing.T) {
	bus := event.NewBus()
	s, _ := newTestServer(t, Deps{Events: bus})

	req := httptest.NewRequest(http.MethodGet, "/v1/events?stream=0", nil)
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("stream=0 should force JSON: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}

	closedBus := event.NewBus()
	closedBus.Close()
	sClosed := New(config.Default(), Deps{Store: s.deps.Store, Events: closedBus})
	req = httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	rec = httptest.NewRecorder()
	sClosed.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Accept SSE should stream: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), ": connected") {
		t.Fatalf("missing initial comment: %q", rec.Body.String())
	}
}

type noFlushWriter struct {
	header http.Header
	status int
	body   strings.Builder
}

func (w *noFlushWriter) Header() http.Header         { return w.header }
func (w *noFlushWriter) WriteHeader(code int)        { w.status = code }
func (w *noFlushWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

func TestEventsStreamRequiresStoreAndFlusher(t *testing.T) {
	s := New(config.Default(), Deps{})
	rec := do(t, s, http.MethodGet, "/v1/events?stream=1", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "server.unavailable") {
		t.Fatalf("no store stream = %d %s", rec.Code, rec.Body.String())
	}

	s2, _ := newTestServer(t, Deps{})
	nf := &noFlushWriter{header: http.Header{}}
	req := httptest.NewRequest(http.MethodGet, "/v1/events?stream=1", nil)
	s2.handleEvents(nf, req)
	if nf.status != http.StatusInternalServerError || !strings.Contains(nf.body.String(), "server.streaming_unsupported") {
		t.Fatalf("no flusher = %d %s", nf.status, nf.body.String())
	}
}

func TestEventsSSEKeepAlive(t *testing.T) {
	s, _ := newTestServer(t, Deps{SSEKeepAlive: time.Millisecond})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/v1/events?stream=1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sawConnected, sawKeepAlive := false, false
	for sc.Scan() {
		switch sc.Text() {
		case ": connected":
			sawConnected = true
		case ": keep-alive":
			sawKeepAlive = true
		}
		if sawConnected && sawKeepAlive {
			break
		}
	}
	if !sawConnected || !sawKeepAlive {
		t.Fatalf("connected=%v keepAlive=%v err=%v", sawConnected, sawKeepAlive, sc.Err())
	}
	cancel()
}
