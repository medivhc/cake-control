package control

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerWiresEventBusIntoSSE(t *testing.T) {
	c, err := New(Options{DBPath: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	ts := httptest.NewServer(c.Handler("test", "abc"))
	defer ts.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/v1/events?stream=1", nil)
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

	c.publishEvent("reconcile.live", "wan0", "warn", "hello sse")
	sc := bufio.NewScanner(resp.Body)
	var payload string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			payload = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if sc.Err() != nil {
		t.Fatalf("scan: %v", sc.Err())
	}
	if !strings.Contains(payload, `"Code":"reconcile.live"`) || !strings.Contains(payload, `"Message":"hello sse"`) {
		t.Fatalf("payload = %q", payload)
	}
	cancel()
}
