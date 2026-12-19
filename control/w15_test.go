package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/dataplane"
	"github.com/medivhc/cake-control/internal/autorate"
	"github.com/medivhc/cake-control/internal/clock"
	"github.com/medivhc/cake-control/internal/store"
	"github.com/medivhc/cake-control/internal/testutil"
)

func controlHandlerRequest(t *testing.T, c *Controller, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	c.Handler("9.9.9", "abc123").ServeHTTP(rec, req)
	return rec
}

func scrapeControlMetrics(t *testing.T, c *Controller) string {
	t.Helper()
	rec := controlHandlerRequest(t, c, http.MethodGet, "/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics = %d body=%s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func assertMetricLines(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, body)
		}
	}
}

func TestObservabilityActivationAutorateAndEvents(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1000, 0).UTC()
	clk := clock.NewVirtual(base)
	snap := dataplane.Snapshot{
		Name: "tuncake", At: base, Health: dataplane.HealthHealthy,
		Links: map[string]dataplane.LinkStats{
			"wan0": {
				Name: "wan0", Up: true, RateBps: 20_000_000,
				BaseDelayNS: int64(20 * time.Millisecond), PeakDelayNS: int64(200 * time.Microsecond),
			},
		},
		Capacity: &dataplane.CapacitySample{Seq: 1, At: base, EstimatedPeakBps: 80_000_000},
	}
	caps := apiv1.Capabilities{
		Name: "tuncake", Version: "test", Proto: 1, Tins: 4,
		TinOrder: []uint8{1, 0, 2, 3},
	}
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithCapabilities(caps), testutil.WithSnapshot(snap))
	c := newAutorateController(t, dp, clk)

	doc := testutil.Document()
	doc.Rules = []apiv1.Rule{{
		ID: "corp", Priority: 10,
		Match:  apiv1.Match{Domains: []string{"corp.example"}},
		Action: apiv1.Action{Class: "best_effort"},
	}}
	if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := c.ActivatePolicy(ctx, doc.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != string(store.StatusApplied) || res.Generation != 1 {
		t.Fatalf("activate = %+v", res)
	}

	c.pollTelemetry(ctx)
	if !c.ObserveDNS("api.corp.example", []netip.Addr{netip.MustParseAddr("10.1.2.3")}, 30*time.Second) {
		t.Fatal("ObserveDNS failed")
	}
	if rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	if rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d %s", rec.Code, rec.Body)
	}

	body := scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_build_info{version="9.9.9",commit="abc123"} 1`,
		`cake_control_up 1`,
		`cake_control_dataplane_up{name="tuncake"} 1`,
		`cake_control_apply_total{name="tuncake",result="ok"} 1`,
		`cake_control_apply_duration_seconds_count{name="tuncake"} 1`,
		`cake_control_generation{scope="desired"} 1`,
		`cake_control_generation{scope="applied"} 1`,
		`cake_control_policy_rules{policy="fixture"} 1`,
		fmt.Sprintf(`cake_control_owner_miss_total{platform=%q} 0`, runtime.GOOS),
		`cake_control_dns_entries{set="default"} 1`,
		`cake_control_autorate_rate_bps{link="wan0"} 20000000`,
		`cake_control_autorate_peak_bps{link="wan0"} 80000000`,
		`cake_control_autorate_state{link="wan0",state="init"} 1`,
		`cake_control_events_total{kind="apply",severity="info"} 1`,
		`cake_control_api_requests_total{method="GET",code="200"} 2`,
	)

	if err := c.SetAutorate("wan0", "codel"); err != nil {
		t.Fatalf("SetAutorate: %v", err)
	}
	sample := testutil.Sample("wan0")
	dec := c.ar.Tick(sample)
	state, ok := c.ar.State("wan0")
	if !ok {
		t.Fatal("autorate state missing after tick")
	}
	// 构造一次降速变更，验证 recordAutorateChange 写入 changes_total 与事件聚合。
	c.arMu.Lock()
	c.arLast["wan0"] = arLastState{State: string(state.State), RateBps: state.RateBps + 1, Disabled: state.Disabled}
	c.arMu.Unlock()
	c.recordAutorateChange(ctx, clk.Now(), "wan0", autorate.ModeCoDel, &sample, dec, false)

	body = scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_autorate_state{link="wan0",state="init"} 1`,
		`cake_control_autorate_changes_total{link="wan0",direction="down"} 1`,
		`cake_control_events_total{kind="autorate.mode",severity="info"} 1`,
		`cake_control_events_total{kind="autorate.state",severity="info"} 1`,
	)

	rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/stats?window=1m")
	if rec.Code != http.StatusOK {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	for _, want := range []string{`"available":true`, `"window":"1m"`, `"event_count"`, `autorate.mode`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("stats missing %q: %s", want, rec.Body)
		}
	}
}

func TestObservabilityApplyFailureAndRollback(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(2000, 0).UTC())
	failLinks := map[string]error{}
	failRollback := false
	dp := testutil.NewFakeDataPlane("tuncake", testutil.WithApplyFunc(
		func(_ context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
			if strings.HasPrefix(req.IdempotencyKey, "rollback:") {
				if failRollback {
					return dataplane.ApplyResult{}, fmt.Errorf("%w: injected rollback failure", dataplane.ErrRejected)
				}
				return dataplane.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
			}
			if err := failLinks[req.Config.Link]; err != nil {
				return dataplane.ApplyResult{}, err
			}
			return dataplane.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
		},
	))
	c := newAutorateController(t, dp, clk)

	doc := testutil.Document()
	doc.Links[0].Rate.Autorate = "off"
	second := doc.Links[0]
	second.Link = "wan1"
	doc.Links = append(doc.Links, second)

	save := func(name string) {
		doc.Name = name
		if _, err := c.store.SaveRevision(ctx, doc, "test"); err != nil {
			t.Fatal(err)
		}
	}
	save("v1")
	if res, err := c.ActivatePolicy(ctx, doc.ID, 1); err != nil {
		t.Fatalf("activate v1: %v res=%+v", err, res)
	}
	body := scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_apply_total{name="tuncake",result="ok"} 2`,
		`cake_control_generation{scope="desired"} 1`,
		`cake_control_generation{scope="applied"} 1`,
	)

	// 注入第二链路 apply 拒绝：第一条成功链路被逆序回滚。
	save("v2")
	failLinks["wan1"] = fmt.Errorf("%w: injected reject", dataplane.ErrRejected)
	res, err := c.ActivatePolicy(ctx, doc.ID, 2)
	if err == nil {
		t.Fatal("expected injected apply failure")
	}
	if res.Status != string(store.StatusDegraded) || res.AppliedGeneration != 1 {
		t.Fatalf("failure result = %+v", res)
	}
	body = scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_apply_total{name="tuncake",result="ok"} 3`,
		`cake_control_apply_total{name="tuncake",result="rejected"} 1`,
		`cake_control_apply_total{name="tuncake",result="rollback_ok"} 1`,
		`cake_control_generation{scope="desired"} 2`,
		`cake_control_generation{scope="applied"} 1`,
		`cake_control_events_total{kind="apply",severity="info"} 1`,
		`cake_control_events_total{kind="apply_failed",severity="warn"} 1`,
	)
	if rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after degraded = %d %s", rec.Code, rec.Body)
	}

	// 回滚也被拒绝：状态 failed，rollback_failed 指标与事件可见。
	save("v3")
	failRollback = true
	res, err = c.ActivatePolicy(ctx, doc.ID, 3)
	if err == nil {
		t.Fatal("expected rollback failure")
	}
	if res.Status != string(store.StatusFailed) {
		t.Fatalf("rollback failure result = %+v", res)
	}
	body = scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_apply_total{name="tuncake",result="ok"} 4`,
		`cake_control_apply_total{name="tuncake",result="rejected"} 2`,
		`cake_control_apply_total{name="tuncake",result="rollback_ok"} 1`,
		`cake_control_apply_total{name="tuncake",result="rollback_failed"} 1`,
		`cake_control_generation{scope="desired"} 3`,
		`cake_control_generation{scope="applied"} 1`,
		`cake_control_events_total{kind="apply_failed",severity="warn"} 2`,
	)
}

func TestObservabilityAutorateFailureMetrics(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewVirtual(time.Unix(0, 0).UTC())
	failAutorate := false
	attempts := 0
	dp := testutil.NewFakeDataPlane("tuncake",
		testutil.WithSnapshot(autorateSnapshot(clk)),
		testutil.WithApplyFunc(func(_ context.Context, req dataplane.ApplyRequest) (dataplane.ApplyResult, error) {
			if failAutorate && strings.HasPrefix(req.IdempotencyKey, "autorate:") {
				attempts++
				return dataplane.ApplyResult{}, fmt.Errorf("%w: injected autorate failure", dataplane.ErrRejected)
			}
			return dataplane.ApplyResult{Accepted: true, AppliedGeneration: req.Generation}, nil
		}),
	)
	c := newAutorateController(t, dp, clk)
	saveAndActivate(t, c, func(doc *apiv1.Document) {
		doc.Links[0].Rate.InitialBps = 40_000_000
	})
	failAutorate = true
	for i := 0; i < 40 && attempts < autorate.MaxApplyFailures; i++ {
		before := attempts
		clk.Advance(250 * time.Millisecond)
		_, err := c.TickAutorate(ctx)
		if attempts > before && err == nil {
			t.Fatal("autorate apply failure was not returned")
		}
		if err != nil && !errors.Is(err, dataplane.ErrRejected) {
			t.Fatalf("unexpected tick error: %v", err)
		}
	}
	if attempts != autorate.MaxApplyFailures {
		t.Fatalf("autorate apply attempts = %d, want %d", attempts, autorate.MaxApplyFailures)
	}
	body := scrapeControlMetrics(t, c)
	assertMetricLines(t, body,
		`cake_control_autorate_state{link="wan0",state="fallback"} 1`,
		fmt.Sprintf(`cake_control_events_total{kind="autorate.apply_failed",severity="warn"} %d`, autorate.MaxApplyFailures),
		`cake_control_events_total{kind="autorate.disabled",severity="error"} 1`,
	)
	rec := controlHandlerRequest(t, c, http.MethodGet, "/v1/readyz")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "autorate consecutive apply failures") {
		t.Fatalf("readyz with disabled autorate = %d %s", rec.Code, rec.Body)
	}
}
