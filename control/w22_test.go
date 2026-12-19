package control

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/medivhc/cake-control/internal/store"
)

func TestHandlerResumesSSEFromLastEventID(t *testing.T) {
	c, err := New(Options{DBPath: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	for _, code := range []string{"first.persisted", "second.persisted"} {
		if err := c.store.AppendEvent(context.Background(), store.Event{
			Severity: "info", Code: code, Message: code, DetailJSON: "{}",
		}); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(c.Handler("test", "abc"))
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/events?stream=1&limit=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	var idLine, dataLine string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "id: ") {
			idLine = line
		}
		if strings.HasPrefix(line, "data: ") {
			dataLine = line
			break
		}
	}
	if idLine != "id: 2" || !strings.Contains(dataLine, "second.persisted") ||
		strings.Contains(dataLine, "first.persisted") {
		t.Fatalf("id=%q data=%q err=%v", idLine, dataLine, sc.Err())
	}
}
