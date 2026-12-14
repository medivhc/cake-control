package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/audit"
	"github.com/medivhc/cake-control/internal/policy"
)

func newTestStore(t *testing.T) *SQLite {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{Path: t.TempDir() + "/state.db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return db
}

func testDocument(name string) policy.Document {
	return policy.Document{
		APIVersion: apiv1.APIVersion,
		ID:         "home",
		Name:       name,
		Priority:   10,
		Links: []policy.LinkPolicy{{
			Link:      "wan0",
			Direction: policy.DirIngress,
			Rate:      policy.RatePolicy{MinBps: 1_000_000, MaxBps: 100_000_000, Autorate: "off", TargetMS: 5, IntervalMS: 100},
			Shaper:    policy.ShaperPolicy{TinMode: "diffserv4", FlowMode: "triple", ACKFilter: "none"},
		}},
		Defaults: policy.Defaults{Class: "best_effort"},
		Rules: []policy.Rule{{
			ID:       "web",
			Priority: 10,
			Match:    policy.Match{Domains: []string{"example.com"}},
			Action:   policy.Action{Class: "best_effort"},
		}},
	}
}

func TestSaveRevisionAndActivateLifecycle(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)

	r1, err := db.SaveRevision(ctx, testDocument("home"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if r1.Revision != 1 || r1.Hash == "" {
		t.Fatalf("unexpected revision: %+v", r1)
	}
	r2, err := db.SaveRevision(ctx, testDocument("home v2"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if r2.Revision != 2 || r2.Hash == r1.Hash {
		t.Fatalf("unexpected second revision: %+v", r2)
	}

	got, err := db.GetRevision(ctx, "home", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "home" {
		t.Fatalf("revision 1 name = %q", got.Name)
	}
	p, err := db.GetPolicy(ctx, "home")
	if err != nil {
		t.Fatal(err)
	}
	if p.LatestRevision != 2 || p.Name != "home v2" {
		t.Fatalf("unexpected policy: %+v", p)
	}
	revs, err := db.ListRevisions(ctx, "home")
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 || revs[0].Revision != 2 || revs[0].CreatedBy != "alice" {
		t.Fatalf("unexpected revisions: %+v", revs)
	}

	gen, err := db.Activate(ctx, "home", 1, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if gen != 1 {
		t.Fatalf("generation = %d, want 1", gen)
	}
	active, err := db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Generation != 1 || active.Revision != 1 || active.DesiredHash != r1.Hash || active.Status != StatusPending {
		t.Fatalf("unexpected active state: %+v", active)
	}

	// rev=0 activates the latest revision and bumps the monotonic generation.
	gen2, err := db.Activate(ctx, "home", 0, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if gen2 != 2 {
		t.Fatalf("generation = %d, want 2", gen2)
	}
	active, err = db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Revision != 2 || active.DesiredHash != r2.Hash {
		t.Fatalf("unexpected active state after latest: %+v", active)
	}

	if err := db.MarkApplied(ctx, uint64(gen2), r2.Hash, StatusApplied, ""); err != nil {
		t.Fatal(err)
	}
	active, err = db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != StatusApplied || active.AppliedGeneration != uint64(gen2) || active.AppliedHash != r2.Hash {
		t.Fatalf("unexpected applied state: %+v", active)
	}

	if err := db.MarkApplied(ctx, uint64(gen), r1.Hash, StatusApplied, ""); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale apply err = %v, want ErrStaleGeneration", err)
	}
	if err := db.MarkDegraded(ctx, uint64(gen2), "dp unreachable"); err != nil {
		t.Fatal(err)
	}
	active, err = db.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active.Status != StatusDegraded || active.LastError != "dp unreachable" {
		t.Fatalf("unexpected degraded state: %+v", active)
	}

	if err := verifyAuditChain(ctx, db); err != nil {
		t.Fatal(err)
	}
}

func TestSaveRevisionRollsBackOnRuleIndexFailure(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)

	doc := testDocument("home")
	doc.Rules = append(doc.Rules, doc.Rules[0]) // duplicate rule id -> PK violation
	if _, err := db.SaveRevision(ctx, doc, "alice"); err == nil {
		t.Fatal("duplicate rule id should fail")
	}
	if _, err := db.GetPolicy(ctx, "home"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("policy after rollback: err = %v, want ErrNotFound", err)
	}
	policies, err := db.ListPolicies(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(policies) != 0 {
		t.Fatalf("policies after rollback = %+v", policies)
	}
	audits, err := db.Audit(ctx, AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 0 {
		t.Fatalf("audit after rollback = %+v", audits)
	}
}

func TestActivateMissingRevision(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)
	if _, err := db.SaveRevision(ctx, testDocument("home"), "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Activate(ctx, "home", 99, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if _, err := db.Activate(ctx, "missing", 1, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func verifyAuditChain(ctx context.Context, db *SQLite) error {
	rows, err := db.db.QueryContext(ctx, `SELECT ts_ms, actor, action, object_type,
		object_id, revision, generation, request_id, result, detail_json,
		prev_hash, hash FROM audit_log ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var entries []audit.Entry
	for rows.Next() {
		var (
			e          audit.Entry
			ts         int64
			detailJSON string
		)
		if err := rows.Scan(&ts, &e.Actor, &e.Action, &e.ObjectType, &e.ObjectID,
			&e.Revision, &e.Generation, &e.RequestID, &e.Result, &detailJSON,
			&e.PrevHash, &e.Hash); err != nil {
			return err
		}
		e.At = fromMS(ts)
		_ = json.Unmarshal([]byte(detailJSON), &e.Detail)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("audit chain is empty")
	}
	return audit.VerifyChain("", entries)
}
