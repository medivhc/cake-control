package rules

import "testing"

func TestNormalizeDomainIDNAAndSuffix(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Example.COM.", "example.com"},
		{"  a.b.example.com  ", "a.b.example.com"},
		{"BÜCHER.Example.", "xn--bcher-kva.example"},
		{"münchen.de", "xn--mnchen-3ya.de"},
		{"例え.テスト.", "xn--r8jz45g.xn--zckzah"},
		{"example。com", "example.com"},
		{"xn--bcher-kva.example", "xn--bcher-kva.example"},
	}
	for _, tc := range cases {
		got, err := NormalizeDomain(tc.in)
		if err != nil {
			t.Fatalf("NormalizeDomain(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"", ".", "*", "-bad.example", "bad-.example", "a..b", "a..", "a_b.example", "exa mple.com", "a/example.com"} {
		if got, err := NormalizeDomain(bad); err == nil {
			t.Errorf("NormalizeDomain(%q) = %q, want error", bad, got)
		}
	}
	if !DomainSuffixMatch("example.com", "a.example.com") {
		t.Fatal("subdomain suffix should match")
	}
	if !DomainSuffixMatch("EXAMPLE.COM.", "example.com") {
		t.Fatal("exact normalized domain should match")
	}
	if DomainSuffixMatch("example.com", "notexample.com") {
		t.Fatal("label boundary suffix must not match notexample.com")
	}
	if !HostMatchesDomains("Shop.BÜCHER.example.", []string{"xn--bcher-kva.example"}) {
		t.Fatal("IDNA host should match punycode pattern")
	}
}
