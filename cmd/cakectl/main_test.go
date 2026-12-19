package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeDoc(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "home.json")
	body := `{"apiVersion":"cake-control/v1","id":"fixture","name":"fixture","links":[],"rules":[]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPolicyValidateApplyAndActivateExitCodes(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	existing := false
	restart := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing bearer token on %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/policies/fixture/validate":
			body, _ := io.ReadAll(r.Body)
			if !bytes.Contains(body, []byte(`"id":"fixture"`)) {
				t.Errorf("validate body = %s", body)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","id":"fixture","valid":true,"diagnostics":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/policies/fixture":
			if existing {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","id":"fixture"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"server.not_found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/policies":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"fixture","revision":1}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/policies/fixture":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"fixture","revision":2}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/policies/fixture/activate":
			w.WriteHeader(http.StatusAccepted)
			if restart {
				_, _ = w.Write([]byte(`{"generation":1,"status":"pending","requires_restart":true}`))
			} else {
				_, _ = w.Write([]byte(`{"generation":1,"status":"applied","requires_restart":false}`))
			}
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"unexpected","detail":"` + r.Method + ` ` + r.URL.Path + `"}`))
		}
	}))
	defer srv.Close()
	doc := writeDoc(t, t.TempDir())

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"policy", "validate", "-f", doc, "--server", srv.URL, "--token", "tok"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"valid":true`) {
		t.Fatalf("validate code=%d out=%s err=%s", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = runWithIO([]string{"--server", srv.URL, "--token", "tok", "policy", "apply", "-f", doc, "--activate"}, &out, &errOut)
	if code != exitRequiresRestart {
		t.Fatalf("apply new+activate code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	want := []string{
		"POST /v1/policies/fixture/validate",
		"GET /v1/policies/fixture",
		"POST /v1/policies",
		"POST /v1/policies/fixture/activate",
	}
	if strings.Join(gotCalls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", gotCalls, want)
	}

	// Existing policy uses PUT; activation without requires_restart exits 0.
	existing = true
	restart = false
	out.Reset()
	errOut.Reset()
	code = runWithIO([]string{"policy", "apply", "-f", doc, "--activate", "--server", srv.URL, "--token", "tok"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("apply existing code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	mu.Lock()
	gotCalls = append([]string(nil), calls...)
	mu.Unlock()
	want = append(want, "GET /v1/policies/fixture", "PUT /v1/policies/fixture", "POST /v1/policies/fixture/activate")
	if strings.Join(gotCalls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", gotCalls, want)
	}
}

func TestValidateInvalidDocumentExitsOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"valid":false,"diagnostics":[{"severity":"error","code":"policy.bad"}]}`))
	}))
	defer srv.Close()
	doc := writeDoc(t, t.TempDir())
	var out, errOut bytes.Buffer
	code := runWithIO([]string{"policy", "validate", "-f", doc, "--server", srv.URL}, &out, &errOut)
	if code != exitFailed {
		t.Fatalf("code = %d, want 1; out=%s err=%s", code, out.String(), errOut.String())
	}
	// Missing -f is a usage error.
	out.Reset()
	errOut.Reset()
	if code := runWithIO([]string{"policy", "validate", "--server", srv.URL}, &out, &errOut); code != exitUsage {
		t.Fatalf("missing file code = %d, want 2", code)
	}
}

func TestErrorMappingAndUnsupportedFollow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/state":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"server.unavailable"}`))
		case "/v1/stats":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"available":false,"snapshot":{}}`))
		case "/v1/policies/fixture/rollback":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"dataplane.requires_restart","detail":"apply requires restart"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"state", "--server", srv.URL}, exitDataPlaneDown},
		{[]string{"stats", "--server", srv.URL}, exitDataPlaneDown},
		{[]string{"events", "--follow", "--server", srv.URL}, exitFailed},
		{[]string{"db", "migrate", "--server", srv.URL}, exitFailed},
		{[]string{"policy", "rollback", "fixture", "--server", srv.URL}, exitRequiresRestart},
		{[]string{"unknown", "--server", srv.URL}, exitUsage},
		{[]string{"state", "--server", "ftp://bad"}, exitUsage},
	} {
		var out, errOut bytes.Buffer
		if code := runWithIO(tc.args, &out, &errOut); code != tc.want {
			t.Errorf("%v code=%d want=%d out=%s err=%s", tc.args, code, tc.want, out.String(), errOut.String())
		}
	}
}

func TestAutorateFilterAuditQueryAndDBBackup(t *testing.T) {
	var mu sync.Mutex
	queries := map[string]url.Values{}
	var backupBody string
	var verifyBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries[r.Method+" "+r.URL.Path] = r.URL.Query()
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/autorate":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","links":[{"link_id":"wan0","mode":"hybrid"},{"link_id":"wan1","mode":"off"}],"rtt_source":"sojourn"}`))
		case "/v1/autorate/wan0":
			if r.Method != http.MethodPost {
				t.Errorf("autorate set method = %s", r.Method)
			}
			body, _ := io.ReadAll(r.Body)
			_, _ = w.Write(body)
		case "/v1/links":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","links":[]}`))
		case "/v1/audit":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","audit":[]}`))
		case "/v1/events":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","events":[]}`))
		case "/v1/db/backup":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			backupBody = string(body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"path":"/tmp/b.db"}`))
		case "/v1/db/verify":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			verifyBody = string(body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"path":"/tmp/b.db","schema_version":1}`))
		case "/v1/policies/fixture":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","id":"fixture"}`))
		case "/v1/policies/fixture/revisions":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","revisions":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"autorate", "status", "--link", "wan0", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("autorate status code=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "wan0") || strings.Contains(out.String(), "wan1") {
		t.Fatalf("filtered autorate = %s", out.String())
	}
	out.Reset()
	code = runWithIO([]string{"autorate", "set", "--link", "wan0", "--mode", "hybrid", "--server", srv.URL}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"mode":"hybrid"`) {
		t.Fatalf("autorate set code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	out.Reset()
	code = runWithIO([]string{"audit", "--since", "1h", "--limit", "5", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("audit code=%d err=%s", code, errOut.String())
	}
	mu.Lock()
	auditQ := queries["GET /v1/audit"]
	mu.Unlock()
	if _, err := time.Parse(time.RFC3339, auditQ.Get("since")); err != nil || auditQ.Get("limit") != "5" {
		t.Fatalf("audit query = %v", auditQ)
	}
	out.Reset()
	code = runWithIO([]string{"events", "--limit", "10", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("events code=%d err=%s", code, errOut.String())
	}
	mu.Lock()
	eventQ := queries["GET /v1/events"]
	mu.Unlock()
	if eventQ.Get("limit") != "10" {
		t.Fatalf("events query = %v", eventQ)
	}
	out.Reset()
	code = runWithIO([]string{"db", "backup", "--to", "/tmp/b.db", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("backup code=%d err=%s", code, errOut.String())
	}
	mu.Lock()
	gotBackup := backupBody
	mu.Unlock()
	if !strings.Contains(gotBackup, `"/tmp/b.db"`) {
		t.Fatalf("backup body = %s", gotBackup)
	}
	out.Reset()
	code = runWithIO([]string{"db", "verify", "--file", "/tmp/b.db", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("verify code=%d err=%s", code, errOut.String())
	}
	mu.Lock()
	gotVerify := verifyBody
	mu.Unlock()
	if !strings.Contains(gotVerify, `"/tmp/b.db"`) {
		t.Fatalf("verify body = %s", gotVerify)
	}
	out.Reset()
	code = runWithIO([]string{"link", "ls", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("link ls code=%d err=%s", code, errOut.String())
	}
	out.Reset()
	code = runWithIO([]string{"policy", "get", "fixture", "--json", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("policy get code=%d err=%s", code, errOut.String())
	}
	out.Reset()
	code = runWithIO([]string{"policy", "revisions", "fixture", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("policy revisions code=%d err=%s", code, errOut.String())
	}
}

func TestDoctorReportsReadinessAndPlatform(t *testing.T) {
	ready := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/version":
			_, _ = w.Write([]byte(`{"apiVersion":"cake-control/v1","version":"1.2.3","commit":"abc"}`))
		case "/v1/readyz":
			if ready {
				_, _ = w.Write([]byte(`{"status":"ready"}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"server.not_ready","detail":"state=degraded"}`))
		case "/v1/state":
			_, _ = w.Write([]byte(`{"generation":2,"applied_generation":2,"status":"applied","policy_id":"home","revision":1,"capabilities":{"tuncake":{"proto":1,"features":["hot-rate"]},"fwdstack":{"proto":1,"features":["config-render"],"limitations":["render-only"]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	code := runWithIO([]string{"doctor", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("doctor code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "[ok]   readyz") || !strings.Contains(out.String(), "[warn] dataplane fwdstack") {
		t.Fatalf("doctor output = %s", out.String())
	}
	ready = false
	out.Reset()
	code = runWithIO([]string{"doctor", "--server", srv.URL}, &out, &errOut)
	if code != exitFailed || !strings.Contains(out.String(), "[fail] readyz") {
		t.Fatalf("unready doctor code=%d out=%s", code, out.String())
	}
}

func TestExtractGlobals(t *testing.T) {
	g, rest, err := extractGlobals([]string{"state", "--socket=/tmp/s", "--token", "x", "extra"})
	if err != nil {
		t.Fatal(err)
	}
	if g.socket != "/tmp/s" || g.token != "x" || strings.Join(rest, ",") != "state,extra" {
		t.Fatalf("g=%+v rest=%v", g, rest)
	}
	if _, _, err := extractGlobals([]string{"state", "--token"}); err == nil {
		t.Fatal("missing flag value must error")
	}
	var out bytes.Buffer
	if code := runWithIO([]string{"version"}, &out, new(bytes.Buffer)); code != exitOK || !strings.Contains(out.String(), "cakectl") {
		t.Fatalf("version code=%d out=%q", code, out.String())
	}
}

func TestJSONRoundTripFilter(t *testing.T) {
	in := []byte(`{"apiVersion":"cake-control/v1","links":[{"link_id":"a"},{"link_id":"b"}],"rtt_source":"sojourn"}`)
	out, found, err := filterAutorateLink(in, "b")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	var env struct {
		Links []struct {
			LinkID string `json:"link_id"`
		} `json:"links"`
	}
	if err := json.Unmarshal(out, &env); err != nil || len(env.Links) != 1 || env.Links[0].LinkID != "b" {
		t.Fatalf("filtered = %s err=%v", out, err)
	}
	if _, found, _ := filterAutorateLink(in, "c"); found {
		t.Fatal("unknown link should not be found")
	}
}
