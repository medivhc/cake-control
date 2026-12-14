package audit

import (
	"testing"
	"time"
)

func TestChainIsAppendOnly(t *testing.T) {
	c := NewChain("")
	a := c.Append(Entry{At: time.Unix(0, 0), Actor: "alice", Action: "policy.activate", Result: "ok"})
	b := c.Append(Entry{At: time.Unix(1, 0), Actor: "alice", Action: "policy.apply", Result: "ok"})
	if a.Hash == "" || b.PrevHash != a.Hash {
		t.Fatalf("chain broken: %+v %+v", a, b)
	}
	if c.Last() != b.Hash {
		t.Fatal("last hash mismatch")
	}
}

func TestVerifyChainDetectsTampering(t *testing.T) {
	c := NewChain("")
	a := c.Append(Entry{At: time.Unix(0, 0), Actor: "alice", Action: "policy.activate", Result: "ok"})
	b := c.Append(Entry{At: time.Unix(1, 0), Actor: "alice", Action: "policy.applied", Result: "ok"})
	if err := VerifyChain("", []Entry{a, b}); err != nil {
		t.Fatalf("valid chain: %v", err)
	}
	tampered := b
	tampered.Result = "failed"
	if err := VerifyChain("", []Entry{a, tampered}); err == nil {
		t.Fatal("tampered entry was accepted")
	}
	if err := VerifyChain("deadbeef", []Entry{a, b}); err == nil {
		t.Fatal("wrong chain head was accepted")
	}
}
