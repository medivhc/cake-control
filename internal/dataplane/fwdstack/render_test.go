package fwdstack

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	public "github.com/medivhc/cake-control/dataplane"
)

const baseYAML = `ifaces:
  - name: wan0
    device: eth0
    queue:
      kind: fq_codel
      user_key: keep-me
  - name: lan0
    device: eth1
routes:
  - dst: 10.0.0.0/8
    via: 192.168.1.1
nat:
  enabled: true
`

func newTestRenderer(t *testing.T) (*Renderer, string) {
	t.Helper()
	path := t.TempDir() + "/fwdstack.yaml"
	if err := os.WriteFile(path, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return NewRenderer(path), path
}

func apply(t *testing.T, r *Renderer, gen uint64, key, link string, fw *public.FwdstackConfig, dry bool) public.ApplyResult {
	t.Helper()
	res, err := r.Apply(context.Background(), public.ApplyRequest{
		Generation:     gen,
		IdempotencyKey: key,
		DryRun:         dry,
		Config:         public.Config{Link: link, Fwdstack: fw},
	})
	if err != nil {
		t.Fatalf("apply %d: %v", gen, err)
	}
	return res
}

func TestRenderOnlyPreservesUserSubtreesAndBacksUp(t *testing.T) {
	r, path := newTestRenderer(t)
	res := apply(t, r, 1, "home:1", "wan0", &public.FwdstackConfig{
		QueueKind: "cake", QueueLimit: 1500, Raw: map[string]string{"wash": "true"},
	}, false)
	if !res.Accepted || !res.RequiresRestart || res.AppliedGeneration != 1 {
		t.Fatalf("res = %+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "render-only") {
		t.Fatalf("warnings = %+v", res.Warnings)
	}

	rendered := readFile(t, path)
	if !strings.Contains(rendered, "routes:") || !strings.Contains(rendered, "nat:") || !strings.Contains(rendered, "user_key: keep-me") {
		t.Fatalf("user subtrees were lost:\n%s", rendered)
	}
	root := parseYAML(t, rendered)
	iface := findIface(t, root, "wan0")
	queue := iface["queue"].(map[string]any)
	if queue["kind"] != "cake" || queue["limit"] != 1500 {
		t.Fatalf("queue = %+v", queue)
	}
	if queue["user_key"] != "keep-me" {
		t.Fatalf("unknown queue key was removed: %+v", queue)
	}
	if _, ok := queue["raw"].(map[string]any)["wash"]; !ok {
		t.Fatalf("raw merge failed: %+v", queue)
	}
	if b1 := readFile(t, path+".bak.1"); b1 != baseYAML {
		t.Fatalf("backup 1 is not the original:\n%s", b1)
	}

	apply(t, r, 2, "home:2", "wan0", &public.FwdstackConfig{QueueKind: "cake", QueueLimit: 2000}, false)
	if b1 := readFile(t, path+".bak.1"); b1 != rendered {
		t.Fatalf("backup 1 was not rotated:\n%s", b1)
	}
	if b2 := readFile(t, path+".bak.2"); b2 != baseYAML {
		t.Fatalf("backup 2 is not the original:\n%s", b2)
	}

	// Same idempotency key returns the cached result without another write.
	before := readFile(t, path)
	replay := apply(t, r, 2, "home:2", "wan0", &public.FwdstackConfig{QueueKind: "cake", QueueLimit: 9999}, false)
	if replay.AppliedGeneration != 2 {
		t.Fatalf("replay = %+v", replay)
	}
	if after := readFile(t, path); after != before {
		t.Fatal("idempotent replay rewrote the config")
	}
}

func TestRenderDryRunAndValidationDoNotWrite(t *testing.T) {
	r, path := newTestRenderer(t)
	apply(t, r, 1, "dry:1", "wan0", &public.FwdstackConfig{QueueKind: "cake", QueueLimit: 1234}, true)
	if got := readFile(t, path); got != baseYAML {
		t.Fatal("dry-run wrote the config")
	}
	if _, err := os.Stat(path + ".bak.1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry-run created a backup")
	}

	r.SetValidator(func([]byte) error { return errors.New("fwdstack check-config failed") })
	if _, err := r.Apply(context.Background(), public.ApplyRequest{
		Generation: 2, IdempotencyKey: "bad:2",
		Config: public.Config{Link: "wan0", Fwdstack: &public.FwdstackConfig{QueueKind: "cake"}},
	}); !errors.Is(err, public.ErrRejected) {
		t.Fatalf("validator err = %v, want ErrRejected", err)
	}
	if got := readFile(t, path); got != baseYAML {
		t.Fatal("invalid render was written")
	}
}

func TestRenderRejectsBadInputsAndConflicts(t *testing.T) {
	r, path := newTestRenderer(t)
	cases := []struct {
		name string
		req  public.ApplyRequest
		want error
	}{
		{
			name: "missing link",
			req: public.ApplyRequest{Generation: 1, IdempotencyKey: "k1",
				Config: public.Config{Link: "mull0", Fwdstack: &public.FwdstackConfig{QueueKind: "cake"}}},
			want: public.ErrRejected,
		},
		{
			name: "bad kind",
			req: public.ApplyRequest{Generation: 1, IdempotencyKey: "k2",
				Config: public.Config{Link: "wan0", Fwdstack: &public.FwdstackConfig{QueueKind: "netem"}}},
			want: public.ErrRejected,
		},
		{
			name: "expected generation",
			req: public.ApplyRequest{Generation: 3, ExpectedGeneration: 2, IdempotencyKey: "k3",
				Config: public.Config{Link: "wan0", Fwdstack: &public.FwdstackConfig{QueueKind: "cake"}}},
			want: public.ErrConflict,
		},
	}
	for _, tc := range cases {
		if _, err := r.Apply(context.Background(), tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if got := readFile(t, path); got != baseYAML {
		t.Fatal("failed apply modified the config")
	}
}

func TestRenderKeepsOnlyFiveBackups(t *testing.T) {
	r, path := newTestRenderer(t)
	for i := 1; i <= 7; i++ {
		apply(t, r, uint64(i), "gen:"+string(rune('0'+i)), "wan0", &public.FwdstackConfig{QueueKind: "cake", QueueLimit: i * 100}, false)
	}
	for i := 1; i <= DefaultBackups; i++ {
		if _, err := os.Stat(path + ".bak." + string(rune('0'+i))); err != nil {
			t.Fatalf("missing backup %d: %v", i, err)
		}
	}
	if _, err := os.Stat(path + ".bak.6"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup 6 should not exist: %v", err)
	}
}

func TestCapabilitiesDoNotClaimHotUpdate(t *testing.T) {
	r := NewRenderer("/nonexistent")
	caps, err := r.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !caps.HasFeature("config-render") || caps.HasFeature("hot-rate") || caps.HasFeature("hot-structural") {
		t.Fatalf("caps = %+v", caps)
	}
	snap, err := r.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Health != public.HealthUnavailable {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func parseYAML(t *testing.T, data string) map[string]any {
	t.Helper()
	var root map[string]any
	if err := yaml.Unmarshal([]byte(data), &root); err != nil {
		t.Fatal(err)
	}
	return root
}

func findIface(t *testing.T, root map[string]any, name string) map[string]any {
	t.Helper()
	list, ok := root["ifaces"].([]any)
	if !ok {
		t.Fatalf("no ifaces: %+v", root)
	}
	for _, item := range list {
		m := item.(map[string]any)
		if m["name"] == name {
			return m
		}
	}
	t.Fatalf("iface %s not found", name)
	return nil
}
