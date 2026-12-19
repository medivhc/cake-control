package config

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// RBACRule 是按客户端身份授予的 HTTP 方法与路径规则（W-24）。
// Client 必须出现在 tls_allowed_clients 中；Methods/Paths 支持 "*"，
// 路径另支持以 "/*" 结尾的前缀匹配（如 /v1/policies/*）。
type RBACRule struct {
	Client  string   `json:"client" yaml:"client"`
	Methods []string `json:"methods" yaml:"methods"`
	Paths   []string `json:"paths" yaml:"paths"`
}

// TLSRBAC 是校验并归一化后的 mTLS 路径/动作规则集合（W-24）。
type TLSRBAC struct {
	rules map[string][]rbacGrant
}

type rbacGrant struct {
	allMethods bool
	methods    map[string]struct{}
	allPaths   bool
	paths      []rbacPath
}

type rbacPath struct {
	exact  string
	prefix string
}

// CompileTLSRBAC 校验并编译 tls_rbac 规则（W-24）。要求每个规则 client
// 都在 tls_allowed_clients 中，且每个 ACL client 都有显式规则（无隐式放行）；
// 客户端名按 TrimSpace 后精确匹配，方法大小写归一为大写。
func CompileTLSRBAC(rules []RBACRule, allowedClients []string) (*TLSRBAC, error) {
	if len(rules) == 0 {
		return nil, errors.New("config: tls_rbac requires at least one rule")
	}
	allowed := make(map[string]struct{}, len(allowedClients))
	for _, raw := range allowedClients {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, errors.New("config: tls_allowed_clients entries must be non-empty")
		}
		allowed[name] = struct{}{}
	}
	out := &TLSRBAC{rules: make(map[string][]rbacGrant, len(rules))}
	for i, rule := range rules {
		client := strings.TrimSpace(rule.Client)
		if client == "" {
			return nil, fmt.Errorf("config: tls_rbac[%d].client is required", i)
		}
		if _, ok := allowed[client]; !ok {
			return nil, fmt.Errorf("config: tls_rbac[%d].client %q is not in tls_allowed_clients", i, client)
		}
		if _, dup := out.rules[client]; dup {
			return nil, fmt.Errorf("config: tls_rbac has duplicate rule for client %q", client)
		}
		grant, err := compileRBACGrant(i, rule)
		if err != nil {
			return nil, err
		}
		out.rules[client] = []rbacGrant{grant}
	}
	for name := range allowed {
		if _, ok := out.rules[name]; !ok {
			return nil, fmt.Errorf("config: tls_rbac missing rule for tls_allowed_clients entry %q", name)
		}
	}
	return out, nil
}

func compileRBACGrant(index int, rule RBACRule) (rbacGrant, error) {
	if len(rule.Methods) == 0 {
		return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].methods must not be empty", index)
	}
	if len(rule.Paths) == 0 {
		return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].paths must not be empty", index)
	}
	g := rbacGrant{methods: make(map[string]struct{}, len(rule.Methods))}
	for _, raw := range rule.Methods {
		method := strings.ToUpper(strings.TrimSpace(raw))
		if method == "" {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].methods contains an empty entry", index)
		}
		if method == "*" {
			g.allMethods = true
			continue
		}
		if !validHTTPMethodToken(method) {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].methods has invalid method %q", index, raw)
		}
		g.methods[method] = struct{}{}
	}
	for _, raw := range rule.Paths {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].paths contains an empty entry", index)
		}
		if pattern == "*" || pattern == "/*" {
			g.allPaths = true
			continue
		}
		if strings.ContainsAny(pattern, "?#") {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].path %q must not contain query or fragment", index, raw)
		}
		if !strings.HasPrefix(pattern, "/") {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].path %q must start with /", index, raw)
		}
		if strings.HasSuffix(pattern, "/*") {
			base := strings.TrimSuffix(pattern, "/*")
			if strings.Contains(base, "*") {
				return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].path %q has unsupported wildcard", index, raw)
			}
			clean := path.Clean(base)
			if clean == "." || clean == "/" {
				g.allPaths = true
				continue
			}
			g.paths = append(g.paths, rbacPath{prefix: clean})
			continue
		}
		if strings.Contains(pattern, "*") {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].path %q wildcard must be * or end with /*", index, raw)
		}
		clean := path.Clean(pattern)
		if !strings.HasPrefix(clean, "/") {
			return rbacGrant{}, fmt.Errorf("config: tls_rbac[%d].path %q must start with /", index, raw)
		}
		g.paths = append(g.paths, rbacPath{exact: clean})
	}
	return g, nil
}

func validHTTPMethodToken(method string) bool {
	if method == "" {
		return false
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			continue
		}
		return false
	}
	return true
}

// Allowed 判断 client 是否允许对 reqPath 执行 method（W-24）。reqPath 先按
// path.Clean 规范化，避免 //、.. 等路径变形绕过规则；未知客户端默认拒绝。
func (p *TLSRBAC) Allowed(client, method, reqPath string) bool {
	if p == nil || client == "" {
		return false
	}
	grants := p.rules[client]
	if len(grants) == 0 {
		return false
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	clean := cleanRequestPath(reqPath)
	for _, grant := range grants {
		if !grant.allMethods {
			if _, ok := grant.methods[method]; !ok {
				continue
			}
		}
		if grant.allPaths {
			return true
		}
		for _, pattern := range grant.paths {
			if pattern.matches(clean) {
				return true
			}
		}
	}
	return false
}

func cleanRequestPath(raw string) string {
	if raw == "" {
		return "/"
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	clean := path.Clean(raw)
	if clean == "." {
		return "/"
	}
	return clean
}

func (p rbacPath) matches(reqPath string) bool {
	if p.prefix != "" {
		return strings.HasPrefix(reqPath, p.prefix+"/")
	}
	return reqPath == p.exact
}
