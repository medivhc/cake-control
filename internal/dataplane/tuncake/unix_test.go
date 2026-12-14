package tuncake

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

type testAdminServer struct {
	t       *testing.T
	ln      net.Listener
	handler func(adminRequest) any
}

func newTestAdminServer(t *testing.T, handler func(adminRequest) any) *testAdminServer {
	t.Helper()
	path := t.TempDir() + "/admin.sock"
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	s := &testAdminServer{t: t, ln: ln, handler: handler}
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *testAdminServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			line, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				return
			}
			var req adminRequest
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			resp := s.handler(req)
			data, err := json.Marshal(resp)
			if err != nil {
				return
			}
			_, _ = conn.Write(append(data, '\n'))
		}()
	}
}

func okResponse(req adminRequest, v any) adminResponse {
	resp := adminResponse{ID: req.ID, OK: true, Proto: 1}
	switch x := v.(type) {
	case adminResponse:
		resp = x
		if resp.ID == "" {
			resp.ID = req.ID
		}
		if resp.Proto == 0 {
			resp.Proto = 1
		}
	case *adminResponse:
		resp = *x
		if resp.ID == "" {
			resp.ID = req.ID
		}
		if resp.Proto == 0 {
			resp.Proto = 1
		}
	}
	return resp
}

func TestUnixClientHelloApplyAndSnapshot(t *testing.T) {
	applied := 0
	srv := newTestAdminServer(t, func(req adminRequest) any {
		switch req.Op {
		case OpHello:
			return adminResponse{Capabilities: capsPtr()}
		case OpApply:
			applied++
			if req.Proto != 1 || req.IdempotencyKey == "" || req.Config == nil || req.Config.Link != "wan0" {
				return adminResponse{Error: &adminError{Code: "invalid_argument", Message: "bad apply"}}
			}
			return adminResponse{OK: true, AppliedGeneration: req.Generation}
		case OpSnapshot:
			return adminResponse{Snapshot: &public.Snapshot{Name: "tuncake", Generation: 7, Health: public.HealthHealthy}}
		default:
			return adminResponse{Error: &adminError{Code: "unknown_op", Message: req.Op}}
		}
	})
	c := NewUnix(srv.ln.Addr().String())
	defer c.Close()

	caps, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Name != "tuncake" || caps.Tins != 4 || !caps.HasFeature("hot-rate") {
		t.Fatalf("caps = %+v", caps)
	}
	res, err := c.Apply(context.Background(), public.ApplyRequest{
		Generation: 7, ExpectedGeneration: 6, IdempotencyKey: "home:7",
		Config: public.Config{Link: "wan0", Tuncake: &public.TuncakeConfig{RateBits: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.AppliedGeneration != 7 || applied != 1 {
		t.Fatalf("res = %+v applied=%d", res, applied)
	}
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Generation != 7 || snap.Name != "tuncake" {
		t.Fatalf("snap = %+v", snap)
	}
}

func TestUnixClientMapsConflictAndRequiresRestart(t *testing.T) {
	srv := newTestAdminServer(t, func(req adminRequest) any {
		switch req.Op {
		case OpHello:
			return adminResponse{Capabilities: capsPtr()}
		case OpApply:
			if req.Generation == 8 {
				return adminResponse{Error: &adminError{Code: "conflict", Message: "generation 6 != 7"}}
			}
			return adminResponse{Error: &adminError{Code: "requires_restart", Message: "tin_mode changed"}}
		}
		return adminResponse{Error: &adminError{Code: "unknown_op"}}
	})
	c := NewUnix(srv.ln.Addr().String())
	defer c.Close()

	_, err := c.Apply(context.Background(), public.ApplyRequest{
		Generation: 8, ExpectedGeneration: 7, IdempotencyKey: "k8",
		Config: public.Config{Link: "wan0", Tuncake: &public.TuncakeConfig{}},
	})
	if !errors.Is(err, public.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	res, err := c.Apply(context.Background(), public.ApplyRequest{
		Generation: 9, ExpectedGeneration: 7, IdempotencyKey: "k9",
		Config: public.Config{Link: "wan0", Tuncake: &public.TuncakeConfig{}},
	})
	if !errors.Is(err, public.ErrRequiresRestart) || !res.RequiresRestart || !res.Accepted {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestUnixClientReconcilesTimeoutWithDescribe(t *testing.T) {
	srv := newTestAdminServer(t, func(req adminRequest) any {
		switch req.Op {
		case OpHello:
			return adminResponse{Capabilities: capsPtr()}
		case OpApply:
			time.Sleep(120 * time.Millisecond)
			return adminResponse{OK: true, AppliedGeneration: req.Generation}
		case OpDescribe:
			return adminResponse{Generation: 42, Capabilities: capsPtrGen(42)}
		}
		return adminResponse{Error: &adminError{Code: "unknown_op"}}
	})
	c := NewUnix(srv.ln.Addr().String())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, err := c.Apply(ctx, public.ApplyRequest{
		Generation: 42, ExpectedGeneration: 41, IdempotencyKey: "k42",
		Config: public.Config{Link: "wan0", Tuncake: &public.TuncakeConfig{}},
	})
	if err != nil {
		t.Fatalf("timeout reconcile: %v", err)
	}
	if !res.Accepted || res.AppliedGeneration != 42 {
		t.Fatalf("res = %+v", res)
	}
}

func TestUnixClientRejectsInvalidRequestAndOversize(t *testing.T) {
	srv := newTestAdminServer(t, func(req adminRequest) any {
		switch req.Op {
		case OpHello:
			return adminResponse{Capabilities: capsPtr()}
		case OpSnapshot:
			return strings.Repeat("x", public.MaxMessageBytes+10)
		}
		return adminResponse{Error: &adminError{Code: "unknown_op"}}
	})
	c := NewUnix(srv.ln.Addr().String())
	defer c.Close()

	if _, err := c.Apply(context.Background(), public.ApplyRequest{Generation: 1}); !errors.Is(err, public.ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if _, err := c.Snapshot(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize err = %v", err)
	}
}

func caps4() apiv1.Capabilities {
	return apiv1.Capabilities{Name: "tuncake", Version: "1.3.0", Proto: 1, Generation: 6, Features: []string{"hot-rate", "flow-stats"}, Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}
}

func capsPtr() *apiv1.Capabilities { c := caps4(); return &c }

func capsPtrGen(gen uint64) *apiv1.Capabilities { c := caps4(); c.Generation = gen; return &c }
