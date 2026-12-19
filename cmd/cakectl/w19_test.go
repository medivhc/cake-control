package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEventsFollowStreamsSSE(t *testing.T) {
	var gotQuery, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, ": connected\n\n")
		fmt.Fprint(w, "id: 7\ndata: {\"ID\":7,\"Code\":\"one\",\"Message\":\"first\"}\n\n")
		fmt.Fprint(w, ": keep-alive\n\n")
		fmt.Fprint(w, "event: event\nid: 8\ndata: {\"ID\":8,\"Code\":\"two\",\"Message\":\"second\"}\r\n\r\n")
		fl.Flush()
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := runWithIO([]string{"events", "--follow", "--limit", "7", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("follow code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if strings.Contains(gotQuery, "stream=1") == false || !strings.Contains(gotQuery, "limit=7") {
		t.Fatalf("query = %q", gotQuery)
	}
	if !strings.Contains(gotAccept, "text/event-stream") {
		t.Fatalf("Accept = %q", gotAccept)
	}
	want := "{\"ID\":7,\"Code\":\"one\",\"Message\":\"first\"}\n{\"ID\":8,\"Code\":\"two\",\"Message\":\"second\"}\n"
	if out.String() != want {
		t.Fatalf("out = %q, want %q", out.String(), want)
	}
}

func TestEventsFollowErrorAndContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/badct/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"events":[]}`))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"server.unavailable"}`))
		}
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	if code := runWithIO([]string{"events", "--follow", "--server", srv.URL + "/badct"}, &out, &errOut); code != exitFailed {
		t.Fatalf("bad content-type code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "text/event-stream") {
		t.Fatalf("bad content-type err=%q", errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := runWithIO([]string{"events", "--follow", "--server", srv.URL}, &out, &errOut); code != exitDataPlaneDown {
		t.Fatalf("503 follow code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
}
