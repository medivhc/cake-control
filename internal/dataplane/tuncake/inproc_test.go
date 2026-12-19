package tuncake

import (
	"context"
	"errors"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	public "github.com/medivhc/cake-control/dataplane"
)

type fakeEngine struct {
	caps      apiv1.Capabilities
	capsErr   error
	applyRes  public.ApplyResult
	applyErr  error
	snap      public.Snapshot
	snapErr   error
	closed    int
	closeErr  error
	applySeen public.ApplyRequest
}

func (f *fakeEngine) Capabilities(context.Context) (apiv1.Capabilities, error) {
	return f.caps, f.capsErr
}
func (f *fakeEngine) Apply(_ context.Context, req public.ApplyRequest) (public.ApplyResult, error) {
	f.applySeen = req
	return f.applyRes, f.applyErr
}
func (f *fakeEngine) Snapshot(context.Context) (public.Snapshot, error) { return f.snap, f.snapErr }
func (f *fakeEngine) Close() error {
	f.closed++
	return f.closeErr
}

func validApplyReq() public.ApplyRequest {
	return public.ApplyRequest{
		Generation: 1, ExpectedGeneration: 0, IdempotencyKey: "k1",
		Config: public.Config{Link: "wan0", Tuncake: &public.TuncakeConfig{RateBits: 1}},
	}
}

func TestInProcNilAndCapabilityErrors(t *testing.T) {
	var nilProc *InProc
	if _, err := nilProc.Capabilities(context.Background()); err == nil {
		t.Fatal("nil Capabilities must fail")
	}
	if _, err := nilProc.Apply(context.Background(), validApplyReq()); err == nil {
		t.Fatal("nil Apply must fail")
	}
	if _, err := nilProc.Snapshot(context.Background()); err == nil {
		t.Fatal("nil Snapshot must fail")
	}
	if err := nilProc.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	p := NewInProc(nil)
	if _, err := p.Capabilities(context.Background()); err == nil {
		t.Fatal("nil engine Capabilities must fail")
	}
	if _, err := p.Apply(context.Background(), validApplyReq()); err == nil {
		t.Fatal("nil engine Apply must fail")
	}
	if _, err := p.Snapshot(context.Background()); err == nil {
		t.Fatal("nil engine Snapshot must fail")
	}

	engErr := errors.New("caps down")
	p = NewInProc(&fakeEngine{capsErr: engErr})
	if _, err := p.Capabilities(context.Background()); !errors.Is(err, engErr) {
		t.Fatalf("caps err = %v", err)
	}
	p = NewInProc(&fakeEngine{caps: apiv1.Capabilities{Name: "tuncake"}}) // missing version/proto
	if _, err := p.Capabilities(context.Background()); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("invalid caps err = %v", err)
	}
	p = NewInProc(&fakeEngine{caps: caps4()})
	caps, err := p.Capabilities(context.Background())
	if err != nil || caps.Name != "tuncake" || caps.Tins != 4 {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
}

func TestInProcApplySnapshotSubscribeClose(t *testing.T) {
	eng := &fakeEngine{}
	p := NewInProc(eng)
	if p.Name() != "tuncake" {
		t.Fatalf("Name = %q", p.Name())
	}
	if _, err := p.Apply(context.Background(), public.ApplyRequest{}); !errors.Is(err, public.ErrInvalidRequest) {
		t.Fatalf("invalid apply err = %v", err)
	}

	engErr := errors.New("engine down")
	eng.applyErr = engErr
	if _, err := p.Apply(context.Background(), validApplyReq()); !errors.Is(err, engErr) {
		t.Fatalf("engine err = %v", err)
	}
	eng.applyErr = nil
	eng.applyRes = public.ApplyResult{Accepted: false}
	if _, err := p.Apply(context.Background(), validApplyReq()); !errors.Is(err, public.ErrRejected) {
		t.Fatalf("rejected err = %v", err)
	}
	eng.applyRes = public.ApplyResult{Accepted: true, AppliedGeneration: 9}
	if _, err := p.Apply(context.Background(), validApplyReq()); !errors.Is(err, public.ErrConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	eng.applyRes = public.ApplyResult{Accepted: true, AppliedGeneration: 1}
	res, err := p.Apply(context.Background(), validApplyReq())
	if err != nil || !res.Accepted || res.AppliedGeneration != 1 || eng.applySeen.IdempotencyKey != "k1" {
		t.Fatalf("apply res=%+v err=%v", res, err)
	}

	eng.snapErr = engErr
	if _, err := p.Snapshot(context.Background()); !errors.Is(err, engErr) {
		t.Fatalf("snapshot err = %v", err)
	}
	eng.snapErr = nil
	eng.snap = public.Snapshot{Name: "tuncake", Health: public.HealthHealthy}
	snap, err := p.Snapshot(context.Background())
	if err != nil || snap.Health != public.HealthHealthy {
		t.Fatalf("snap=%+v err=%v", snap, err)
	}
	if ch, err := p.Subscribe(context.Background()); ch != nil || !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("subscribe ch=%v err=%v", ch, err)
	}
	if err := p.Close(); err != nil || eng.closed != 1 {
		t.Fatalf("close err=%v count=%d", err, eng.closed)
	}
}
