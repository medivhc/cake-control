package server

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/event"
	"github.com/medivhc/cake-control/internal/store"
)

func seedSSEEvents(t *testing.T, st *store.SQLite) {
	t.Helper()
	for i, code := range []string{"e1", "e2", "e3", "e4"} {
		if err := st.AppendEvent(context.Background(), store.Event{
			Severity: "info", Code: code, Message: code, DetailJSON: "{}",
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
}

func sseRecorder(t *testing.T, s *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestEventsSSELastEventIDResumesAfterCursor(t *testing.T) {
	bus := event.NewBus()
	bus.Close()
	s, st := newTestServer(t, Deps{Events: bus})
	seedSSEEvents(t, st)

	rec := sseRecorder(t, s, "/v1/events?stream=1&limit=10", map[string]string{"Last-Event-ID": "2"})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status = %d content-type = %q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, "id: 1\n") || strings.Contains(body, "id: 2\n") {
		t.Fatalf("replayed events at/before cursor: %q", body)
	}
	if !strings.Contains(body, "id: 3\n") || !strings.Contains(body, "id: 4\n") {
		t.Fatalf("missing resumed events: %q", body)
	}
	if strings.Index(body, `"Code":"e3"`) > strings.Index(body, `"Code":"e4"`) {
		t.Fatalf("resumed events not ascending: %q", body)
	}

	// Query-parameter alias and limit cap after cursor.
	rec = sseRecorder(t, s, "/v1/events?stream=1&last_event_id=1&limit=2", nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "id: 2\n") ||
		!strings.Contains(body, "id: 3\n") || strings.Contains(body, "id: 4\n") {
		t.Fatalf("query cursor limit body = %q status=%d", body, rec.Code)
	}
}

func TestEventsSSELastEventIDBeyondLatestThenLive(t *testing.T) {
	bus := event.NewBus()
	s, st := newTestServer(t, Deps{Events: bus, SSEKeepAlive: time.Hour})
	seedSSEEvents(t, st)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/v1/events?stream=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", "99")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	bus.Publish(event.Event{Kind: "live.after.cursor", Severity: "info", Message: "live"})
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	frame := readSSEFrame(t, sc)
	if frame.id != "" || !strings.Contains(frame.data, `"Code":"live.after.cursor"`) {
		t.Fatalf("live frame = %+v", frame)
	}
	cancel()
}

func TestEventsSSELastEventIDClosedBusBeyondLatest(t *testing.T) {
	bus := event.NewBus()
	bus.Close()
	s, st := newTestServer(t, Deps{Events: bus})
	seedSSEEvents(t, st)
	rec := sseRecorder(t, s, "/v1/events?stream=1", map[string]string{"Last-Event-ID": "99"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "data:") {
		t.Fatalf("unexpected replay beyond latest: %q", rec.Body.String())
	}
}

func TestEventsSSELastEventIDInvalidAndPrecedence(t *testing.T) {
	bus := event.NewBus()
	bus.Close()
	s, st := newTestServer(t, Deps{Events: bus})
	seedSSEEvents(t, st)

	for _, tc := range []struct {
		path    string
		headers map[string]string
	}{
		{"/v1/events?stream=1", map[string]string{"Last-Event-ID": "abc"}},
		{"/v1/events?stream=1", map[string]string{"Last-Event-ID": "-1"}},
		{"/v1/events?stream=1&last_event_id=bad", nil},
		{"/v1/events?stream=1", map[string]string{"Last-Event-ID": "1.5"}},
	} {
		rec := sseRecorder(t, s, tc.path, tc.headers)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "events.invalid_last_event_id") {
			t.Errorf("%s %v = %d %s", tc.path, tc.headers, rec.Code, rec.Body.String())
		}
	}

	// Valid header wins over invalid query alias.
	rec := sseRecorder(t, s, "/v1/events?stream=1&last_event_id=bad", map[string]string{"Last-Event-ID": "3"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "id: 4\n") ||
		strings.Contains(rec.Body.String(), "id: 3\n") {
		t.Fatalf("header precedence = %d %s", rec.Code, rec.Body.String())
	}
}

type eventsStoreWithoutResumer struct {
	store.Store
}

func TestEventsSSELastEventIDFallbackAndError(t *testing.T) {
	bus := event.NewBus()
	bus.Close()
	s, st := newTestServer(t, Deps{Events: bus})
	seedSSEEvents(t, st)

	fallback := New(s.cfg, Deps{Store: eventsStoreWithoutResumer{Store: st}, Events: bus})
	rec := sseRecorder(t, fallback, "/v1/events?stream=1&limit=10", map[string]string{"Last-Event-ID": "2"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "id: 3\n") ||
		!strings.Contains(rec.Body.String(), "id: 4\n") ||
		strings.Contains(rec.Body.String(), "id: 2\n") {
		t.Fatalf("fallback replay = %d %s", rec.Code, rec.Body.String())
	}

	failing := New(s.cfg, Deps{Store: resumeErrStore{Store: st, err: errors.New("resume boom")}, Events: bus})
	rec = sseRecorder(t, failing, "/v1/events?stream=1", map[string]string{"Last-Event-ID": "1"})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "resume boom") {
		t.Fatalf("resume error = %d %s", rec.Code, rec.Body.String())
	}
}

type resumeErrStore struct {
	store.Store
	err error
}

func (s resumeErrStore) ListEventsAfter(context.Context, int64, int) ([]store.Event, error) {
	return nil, s.err
}
