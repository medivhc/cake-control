package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

type fakeAutorateSetter struct {
	link, mode string
	err        error
	calls      int
}

func (f *fakeAutorateSetter) SetAutorate(link, mode string) error {
	f.calls++
	f.link = link
	f.mode = mode
	return f.err
}

func TestAutorateSetWiredCallsSetter(t *testing.T) {
	setter := &fakeAutorateSetter{}
	s, _ := newTestServer(t, Deps{Autorate: setter})
	rec := do(t, s, http.MethodPost, "/v1/autorate/wan0", []byte(`{"mode":"hybrid"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if setter.calls != 1 || setter.link != "wan0" || setter.mode != "hybrid" {
		t.Fatalf("setter = %+v", setter)
	}
	if !strings.Contains(rec.Body.String(), `"rtt_source":"sojourn"`) {
		t.Fatalf("response missing rtt_source: %s", rec.Body)
	}
}

func TestAutorateSetRejectsInvalidMode(t *testing.T) {
	setter := &fakeAutorateSetter{}
	s, _ := newTestServer(t, Deps{Autorate: setter})
	rec := do(t, s, http.MethodPost, "/v1/autorate/wan0", []byte(`{"mode":"bogus"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "autorate.invalid_mode") {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if setter.calls != 0 {
		t.Fatalf("setter called for invalid mode: %+v", setter)
	}
	rec = do(t, s, http.MethodPost, "/v1/autorate/wan0", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid json status = %d body=%s", rec.Code, rec.Body)
	}
}

func TestAutorateSetMapsUnknownLinkAndFailure(t *testing.T) {
	setter := &fakeAutorateSetter{err: fmt.Errorf("%w: wan9", autorate.ErrUnknownLink)}
	s, _ := newTestServer(t, Deps{Autorate: setter})
	rec := do(t, s, http.MethodPost, "/v1/autorate/wan9", []byte(`{"mode":"codel"}`))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "autorate.unknown_link") {
		t.Fatalf("unknown link status = %d body=%s", rec.Code, rec.Body)
	}
	setter.err = errors.New("store down")
	rec = do(t, s, http.MethodPost, "/v1/autorate/wan0", []byte(`{"mode":"codel"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "autorate.set_failed") {
		t.Fatalf("generic failure status = %d body=%s", rec.Code, rec.Body)
	}
}

func TestAutorateListIncludesRttSourceSojourn(t *testing.T) {
	s, st := newTestServer(t, Deps{})
	ctx := context.Background()
	if _, err := st.SaveRevision(ctx, testutil.Document(), "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAutorate(ctx, store.AutorateState{
		LinkID: "wan0", Mode: "hybrid", State: "probe", RateBps: 93_750_000,
		MinBps: 1_000_000, MaxBps: 1_000_000_000, PeakBps: 100_000_000,
		BaseDelayNS: int64(20 * time.Millisecond), PeakDelayNS: int64(200 * time.Microsecond),
		TargetNS: int64(5 * time.Millisecond), IntervalNS: int64(100 * time.Millisecond),
		LastChange: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodGet, "/v1/autorate", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"rtt_source":"sojourn"`, `"link_id":"wan0"`, `"mode":"hybrid"`,
		`"state":"probe"`, `"rate_bps":93750000`, `"peak_bps":100000000`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}
