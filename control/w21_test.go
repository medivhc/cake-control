package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandlerExposesOnlineMigrate(t *testing.T) {
	c, err := New(Options{DBPath: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	ts := httptest.NewServer(c.Handler("test", "abc"))
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/db/migrate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["schema_version"] != float64(1) || body["applied_migrations"] != float64(0) {
		t.Fatalf("body = %+v", body)
	}
}
