package rules

import (
	"net/netip"
	"testing"
)

func TestSuffixTrieSuffixSemantics(t *testing.T) {
	tr := newSuffixTrie()
	if err := tr.insert("example.com", 1); err != nil {
		t.Fatal(err)
	}
	if err := tr.insert("a.example.com", 2); err != nil {
		t.Fatal(err)
	}
	if err := tr.insert("example.com", 1); err != nil {
		t.Fatal(err)
	}
	if got := tr.match("a.example.com"); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("match sub = %v, want [1 2]", got)
	}
	if got := tr.match("b.example.com."); len(got) != 1 || got[0] != 1 {
		t.Fatalf("match sibling = %v, want [1]", got)
	}
	if got := tr.match("notexample.com"); len(got) != 0 {
		t.Fatalf("match boundary = %v, want empty", got)
	}
	if tr.size() != 2 {
		t.Fatalf("size = %d, want 2 (dedup)", tr.size())
	}
	if err := tr.insert("*", 3); err == nil {
		t.Fatal("invalid pattern inserted")
	}
}

func TestCIDRTrieDualStackLongestPrefix(t *testing.T) {
	tr := newCIDRTrie()
	for _, tc := range []struct {
		cidr string
		idx  int
	}{
		{"10.0.0.0/8", 1},
		{"10.1.0.0/16", 2},
		{"2001:db8::/32", 3},
		{"2001:db8:1::/48", 4},
	} {
		if err := tr.insert(tc.cidr, tc.idx); err != nil {
			t.Fatalf("insert %s: %v", tc.cidr, err)
		}
	}
	if got := tr.lookup(netip.MustParseAddr("10.1.2.3")); len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("v4 lookup = %v, want [2 1]", got)
	}
	if got := tr.lookup(netip.MustParseAddr("::ffff:10.1.2.3")); len(got) != 2 || got[0] != 2 {
		t.Fatalf("v4-mapped lookup = %v", got)
	}
	if got := tr.lookup(netip.MustParseAddr("2001:db8:1::5")); len(got) != 2 || got[0] != 4 || got[1] != 3 {
		t.Fatalf("v6 lookup = %v, want [4 3]", got)
	}
	if got := tr.lookup(netip.MustParseAddr("192.0.2.1")); len(got) != 0 {
		t.Fatalf("unexpected match = %v", got)
	}
	if got := tr.match("not-an-ip"); got != nil {
		t.Fatalf("invalid addr matched: %v", got)
	}
}
