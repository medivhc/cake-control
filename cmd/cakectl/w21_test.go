package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDBMigrateCallsEndpointAndPrintsResult(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"schema_version":1,"expected_schema_version":1,"migrations":1,"applied_migrations":1}`))
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	code := runWithIO([]string{"db", "migrate", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/db/migrate" || len(gotBody) != 0 {
		t.Fatalf("request = %s %s body=%q", gotMethod, gotPath, gotBody)
	}
	if !strings.Contains(out.String(), `"applied_migrations":1`) {
		t.Fatalf("out = %s", out.String())
	}
}

func TestDBMigrateMapsErrorsAndRejectsArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "readonly") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"server.degraded_readonly","detail":"database unavailable"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"db.migrate_failed","detail":"checksum mismatch"}`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"db", "migrate", "--server", srv.URL}, exitFailed},
		{[]string{"db", "migrate", "--server", srv.URL, "--token", "readonly"}, exitDataPlaneDown},
		{[]string{"db", "migrate", "extra", "--server", srv.URL}, exitUsage},
	} {
		var out, errOut bytes.Buffer
		if code := runWithIO(tc.args, &out, &errOut); code != tc.want {
			t.Errorf("%v code=%d want=%d out=%s err=%s", tc.args, code, tc.want, out.String(), errOut.String())
		}
	}
	// Usage error must not reach the server.
	var out, errOut bytes.Buffer
	if code := runWithIO([]string{"db", "migrate", "--server", "http://127.0.0.1:1"}, &out, &errOut); code == exitOK {
		t.Fatal("unreachable server must not return success")
	}
}
