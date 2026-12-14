package dataplane

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

// TestApplyRequestWireIsFrozen locks the admin/proto=1 DTO field names. Adding
// fields is allowed only when they are backward compatible; renaming or
// removing one requires proto=2.
func TestApplyRequestWireIsFrozen(t *testing.T) {
	ecn, limit := true, 1000
	req := ApplyRequest{
		Generation:         42,
		ExpectedGeneration: 41,
		IdempotencyKey:     "policy:home:rev7:42",
		DryRun:             true,
		Config: Config{
			Link:      "wan0",
			Direction: "egress",
			Tuncake: &TuncakeConfig{
				RateBits: 100_000_000, TargetNS: 5_000_000, IntervalNS: 100_000_000,
				TinMode: "diffserv4", FlowMode: "triple", ECN: &ecn,
				Overhead: intPtr(-14), MPU: intPtr(64), ACKFilter: "filter",
				Limit: &limit, AutorateIngress: &ecn,
			},
			Fwdstack: &FwdstackConfig{QueueKind: "cake", QueueLimit: 1000, Raw: map[string]string{"wash": "true"}},
		},
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"generation":42,"expected_generation":41,"idempotency_key":"policy:home:rev7:42","dry_run":true,"config":{"link":"wan0","direction":"egress","tuncake":{"rate_bits":100000000,"target_ns":5000000,"interval_ns":100000000,"tin_mode":"diffserv4","flow_mode":"triple","ecn":true,"overhead":-14,"mpu":64,"ack_filter":"filter","limit":1000,"autorate_ingress":true},"fwdstack":{"queue_kind":"cake","queue_limit":1000,"raw":{"wash":"true"}}}}`
	if string(data) != want {
		t.Fatalf("wire drifted:\n got %s\nwant %s", data, want)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("valid request: %v", err)
	}
}

func TestApplyRequestValidation(t *testing.T) {
	base := ApplyRequest{Generation: 1, IdempotencyKey: "k", Config: Config{Link: "wan0", Fwdstack: &FwdstackConfig{}}}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mut  func(*ApplyRequest)
	}{
		{"no generation", func(r *ApplyRequest) { r.Generation = 0 }},
		{"no key", func(r *ApplyRequest) { r.IdempotencyKey = " " }},
		{"expected ahead", func(r *ApplyRequest) { r.ExpectedGeneration = 2 }},
		{"no link", func(r *ApplyRequest) { r.Config.Link = "" }},
		{"no config body", func(r *ApplyRequest) { r.Config.Fwdstack = nil }},
	}
	for _, tc := range cases {
		req := base
		tc.mut(&req)
		if err := req.Validate(); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", tc.name, err)
		}
	}
}

func TestCapabilitiesValidate(t *testing.T) {
	if err := (apiv1.Capabilities{Name: "tuncake", Proto: 1, Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (apiv1.Capabilities{Name: "tuncake", Proto: 2}).Validate(); err == nil {
		t.Fatalf("proto 2 err = %v", err)
	}
	if err := (apiv1.Capabilities{Name: "x", Proto: 1, Tins: 3, TinOrder: []uint8{1, 1, 2}}).Validate(); err == nil {
		t.Fatalf("duplicate tin err = %v", err)
	}
	caps := apiv1.Capabilities{Name: "fwdstack", Proto: 1, Features: []string{"config-render"}}
	if !caps.HasFeature("config-render") || caps.HasFeature("hot-rate") {
		t.Fatal("HasFeature is wrong")
	}
	if err := (apiv1.Capabilities{Name: "", Proto: 1}).Validate(); !strings.Contains(err.Error(), "name") {
		t.Fatalf("empty name err = %v", err)
	}
}

func intPtr(v int) *int { return &v }
