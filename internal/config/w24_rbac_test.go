package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validW24Config() Config {
	cfg := Default()
	cfg.DBPath = "/tmp/w24/state.db"
	cfg.Listen = "127.0.0.1:8443"
	cfg.TLSCertFile = "/tmp/w24/server.crt"
	cfg.TLSKeyFile = "/tmp/w24/server.key"
	cfg.TLSClientCAFile = "/tmp/w24/ca.pem"
	cfg.TLSAllowedClients = []string{"alice", "bob", "dave"}
	cfg.TLSRBAC = []RBACRule{
		{Client: "alice", Methods: []string{"get", "HEAD"}, Paths: []string{"/v1/state", "/v1/policies/*", "/metrics"}},
		{Client: "bob", Methods: []string{"GET", "POST", "PUT"}, Paths: []string{"/v1/policies", "/v1/policies/*"}},
		{Client: "dave", Methods: []string{"*"}, Paths: []string{"*"}},
	}
	return cfg
}

func TestTLSRBACLoadValidateAndCompile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rbac.yaml")
	body := `db_path: /tmp/w24/state.db
listen: 127.0.0.1:8443
tls_cert_file: /tmp/w24/server.crt
tls_key_file: /tmp/w24/server.key
tls_client_ca_file: /tmp/w24/ca.pem
tls_allowed_clients:
  - alice
  - bob
  - dave
tls_rbac:
  - client: alice
    methods: [get, HEAD]
    paths: ["/v1/state", "/v1/policies/*", "/metrics"]
  - client: bob
    methods: [GET, POST, PUT]
    paths: ["/v1/policies", "/v1/policies/*"]
  - client: dave
    methods: ["*"]
    paths: ["*"]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load yaml tls_rbac: %v", err)
	}
	if len(cfg.TLSRBAC) != 3 || cfg.TLSRBAC[0].Client != "alice" {
		t.Fatalf("TLSRBAC = %+v", cfg.TLSRBAC)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate valid tls_rbac: %v", err)
	}

	jsonPath := filepath.Join(dir, "rbac.json")
	jsonBody := `{"db_path":"/tmp/w24/state.db","listen":"127.0.0.1:8443","tls_cert_file":"s.crt","tls_key_file":"s.key","tls_client_ca_file":"ca.pem","tls_allowed_clients":["alice"],"tls_rbac":[{"client":"alice","methods":["GET"],"paths":["/v1/state"]}]}`
	if err := os.WriteFile(jsonPath, []byte(jsonBody), 0o600); err != nil {
		t.Fatal(err)
	}
	jsonCfg, err := Load(jsonPath)
	if err != nil || len(jsonCfg.TLSRBAC) != 1 || jsonCfg.TLSRBAC[0].Methods[0] != "GET" {
		t.Fatalf("load json tls_rbac: cfg=%+v err=%v", jsonCfg.TLSRBAC, err)
	}

	compiled, err := CompileTLSRBAC(cfg.TLSRBAC, cfg.TLSAllowedClients)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		client, method, path string
		want                 bool
	}{
		{"alice", "GET", "/v1/state", true},
		{"alice", "get", "/v1/state", true},
		{"alice", "HEAD", "/v1/state", true},
		{"alice", "HEAD", "/v1/state/", true},
		{"alice", "GET", "/metrics", true},
		{"alice", "GET", "/v1/policies/home", true},
		{"alice", "GET", "/v1/policies/home/revisions", true},
		{"alice", "GET", "/v1/policies", false},
		{"alice", "GET", "/v1/policies/", false},
		{"alice", "GET", "/v1/policies/../state", true},
		{"alice", "GET", "/v1/state/../db/backup", false},
		{"alice", "POST", "/v1/state", false},
		{"alice", "DELETE", "/v1/state", false},
		{"alice", "GET", "/v1/db/backup", false},
		{"bob", "GET", "/v1/policies", true},
		{"bob", "POST", "/v1/policies", true},
		{"bob", "PUT", "/v1/policies/home", true},
		{"bob", "GET", "/v1/policies/home", true},
		{"bob", "DELETE", "/v1/policies/home", false},
		{"bob", "GET", "/v1/state", false},
		{"dave", "DELETE", "/v1/db/backup", true},
		{"dave", "PATCH", "/", true},
		{"carol", "GET", "/v1/state", false},
		{"", "GET", "/v1/state", false},
	}
	for _, tc := range cases {
		if got := compiled.Allowed(tc.client, tc.method, tc.path); got != tc.want {
			t.Errorf("Allowed(%q,%q,%q)=%v want %v", tc.client, tc.method, tc.path, got, tc.want)
		}
	}

	rootOnly, err := CompileTLSRBAC([]RBACRule{
		{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/*", "/"}},
	}, []string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	if !rootOnly.Allowed("alice", "GET", "/anything/deep") || !rootOnly.Allowed("alice", "GET", "/") {
		t.Fatal("/ * should match all paths")
	}
	if rootOnly.Allowed("alice", "POST", "/anything") {
		t.Fatal("rootOnly POST should be denied")
	}
	if (*TLSRBAC)(nil).Allowed("dave", "GET", "/") {
		t.Fatal("nil TLSRBAC must deny")
	}
}

func TestTLSRBACValidationErrors(t *testing.T) {
	rule := func() RBACRule {
		return RBACRule{Client: "alice", Methods: []string{"GET"}, Paths: []string{"/v1/state"}}
	}
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"without mtls", func(c *Config) {
			*c = Default()
			c.TLSRBAC = []RBACRule{rule()}
		}, "tls_rbac requires mTLS"},
		{"empty client", func(c *Config) {
			c.TLSRBAC[0].Client = " "
		}, "client is required"},
		{"unknown client", func(c *Config) {
			c.TLSRBAC[0].Client = "carol"
		}, "not in tls_allowed_clients"},
		{"missing allowed client rule", func(c *Config) {
			c.TLSAllowedClients = append(c.TLSAllowedClients, "carol")
		}, "missing rule for tls_allowed_clients entry \"carol\""},
		{"duplicate client", func(c *Config) {
			c.TLSRBAC = append(c.TLSRBAC, rule())
		}, "duplicate rule"},
		{"no methods", func(c *Config) {
			c.TLSRBAC[0].Methods = nil
		}, "methods must not be empty"},
		{"empty method", func(c *Config) {
			c.TLSRBAC[0].Methods = []string{" "}
		}, "methods contains an empty entry"},
		{"invalid method", func(c *Config) {
			c.TLSRBAC[0].Methods = []string{"GE T"}
		}, "invalid method"},
		{"no paths", func(c *Config) {
			c.TLSRBAC[0].Paths = nil
		}, "paths must not be empty"},
		{"empty path", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{""}
		}, "paths contains an empty entry"},
		{"relative path", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{"v1/state"}
		}, "must start with /"},
		{"query in path", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{"/v1/state?x=1"}
		}, "must not contain query or fragment"},
		{"fragment in path", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{"/v1/state#x"}
		}, "must not contain query or fragment"},
		{"unsupported wildcard", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{"/v1/*/state"}
		}, "wildcard must be * or end with /*"},
		{"prefix with extra wildcard", func(c *Config) {
			c.TLSRBAC[0].Paths = []string{"/v1/*/state/*"}
		}, "unsupported wildcard"},
	}
	for _, tc := range cases {
		cfg := validW24Config()
		tc.mut(&cfg)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want contains %q", tc.name, err, tc.want)
		}
	}

	if _, err := CompileTLSRBAC(nil, []string{"alice"}); err == nil || !strings.Contains(err.Error(), "at least one rule") {
		t.Fatalf("empty rules err = %v", err)
	}
	if _, err := CompileTLSRBAC([]RBACRule{rule()}, []string{" "}); err == nil || !strings.Contains(err.Error(), "tls_allowed_clients entries must be non-empty") {
		t.Fatalf("blank allowed err = %v", err)
	}
}
