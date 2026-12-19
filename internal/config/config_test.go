package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadYAMLAndJSONCompatibility(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yamlBody := `db_path: /tmp/cake/state.db
socket: /tmp/cake/control.sock
tick_ms: 500
apply_timeout_ms: 3000
log_level: debug
retention:
  audit_days: 30
  events_days: 7
  samples_days: 3
  telemetry_days: 14
`
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.DBPath != "/tmp/cake/state.db" || got.Socket != "/tmp/cake/control.sock" ||
		got.TickMS != 500 || got.ApplyTimeoutMS != 3000 || got.LogLevel != "debug" ||
		got.Retention.AuditDays != 30 || got.Retention.TelemetryDays != 14 {
		t.Fatalf("yaml config = %+v", got)
	}
	// Omitted fields keep Default values.
	if got.DataplaneSocket != "" || got.Listen != "" {
		t.Fatalf("omitted fields not defaulted: %+v", got)
	}

	jsonPath := filepath.Join(dir, "config.json")
	jsonBody := `{"db_path":"/tmp/cake/json.db","tick_ms":250,"apply_timeout_ms":5000,"log_level":"info"}`
	if err := os.WriteFile(jsonPath, []byte(jsonBody), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Load(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.DBPath != "/tmp/cake/json.db" || got.Retention.AuditDays != 180 {
		t.Fatalf("json config = %+v", got)
	}
}

func TestValidateRejectsUnsafeOrInvalidRuntimeConfig(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"empty db", func(c *Config) { c.DBPath = " " }, "db_path"},
		{"tick", func(c *Config) { c.TickMS = 0 }, "tick_ms"},
		{"timeout", func(c *Config) { c.ApplyTimeoutMS = -1 }, "apply_timeout_ms"},
		{"log level", func(c *Config) { c.LogLevel = "verbose" }, "log_level"},
		{"negative retention", func(c *Config) { c.Retention.EventsDays = -1 }, "retention"},
		{"tcp without token", func(c *Config) { c.Listen = "127.0.0.1:8080" }, "auth_token"},
		{"tcp non-loopback", func(c *Config) {
			c.Listen = "0.0.0.0:8080"
			c.AuthToken = "secret"
		}, "loopback"},
		{"tcp missing port", func(c *Config) {
			c.Listen = "127.0.0.1"
			c.AuthToken = "secret"
		}, "host:port"},
	}
	for _, tc := range cases {
		cfg := Default()
		tc.mut(&cfg)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want contains %q", tc.name, err, tc.want)
		}
	}
	ok := Default()
	ok.Listen = "127.0.0.1:8080"
	ok.AuthToken = "secret"
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid loopback TCP config: %v", err)
	}
	ok.Listen = "localhost:8080"
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid localhost TCP config: %v", err)
	}
}

func TestRequireDataPlaneDefaultAndExplicitDisable(t *testing.T) {
	if !Default().RequireDataPlane {
		t.Fatal("require_dataplane must default true")
	}
	dir := t.TempDir()
	off := filepath.Join(dir, "off.yaml")
	if err := os.WriteFile(off, []byte("db_path: /tmp/off.db\nrequire_dataplane: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(off)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequireDataPlane {
		t.Fatalf("explicit false not honoured: %+v", cfg)
	}
	on := filepath.Join(dir, "on.json")
	if err := os.WriteFile(on, []byte(`{"db_path":"/tmp/on.db"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(on)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RequireDataPlane {
		t.Fatalf("omitted require_dataplane lost default: %+v", cfg)
	}
}
