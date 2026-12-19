package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEventsFollowLastEventIDSendsHeader(t *testing.T) {
	var gotHeader string
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		gotHeader = r.Header.Get("Last-Event-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": connected\n\n")
		fmt.Fprint(w, "id: 8\ndata: {\"ID\":8,\"Code\":\"resumed\"}\n\n")
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"events", "--follow", "--last-event-id", "7", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if gotHeader != "7" || requests != 1 {
		t.Fatalf("Last-Event-ID=%q requests=%d", gotHeader, requests)
	}
	if !strings.Contains(out.String(), `"Code":"resumed"`) {
		t.Fatalf("out = %q", out.String())
	}
}

func TestEventsLastEventIDValidation(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, args := range [][]string{
		{"events", "--follow", "--last-event-id", "abc", "--server", srv.URL},
		{"events", "--follow", "--last-event-id", "-1", "--server", srv.URL},
		{"events", "--last-event-id", "7", "--server", srv.URL},
	} {
		var out, errOut bytes.Buffer
		if code := runWithIO(args, &out, &errOut); code != exitUsage {
			t.Errorf("%v code=%d want=%d out=%s err=%s", args, code, exitUsage, out.String(), errOut.String())
		}
	}
	if requests != 0 {
		t.Fatalf("invalid flags reached server %d times", requests)
	}
}
