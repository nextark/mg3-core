package arbiter

// The read-only lease-status enumeration (the switch's idle boundary,
// an internal design note §2(c)). POS: every open row is reported with its recorded
// facts and a proven owner. NEG/honesty: an unproven owner is FLAGGED, never
// hidden (an unreaped row is exactly where idleness cannot be proven), a
// released flip-anchor row is not an open lease (but the row persists — the
// exclusion is the rule, not row deletion), and an empty store reads empty
// without error. Every case drives the public Acquire/Renew/Release surface to
// seed state and reads the exported OpenLeases.

import "testing"

// TestStatusOpenLeasesReportsEveryOpenRow is the POS: grants on both governed
// cards are enumerated with their recorded identity facts and proven owners.
func TestStatusOpenLeasesReportsEveryOpenRow(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // the status read is about rows; give the 2nd card its fence headroom
	if res := a.Acquire(req("w1", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant w1: %s", res.State)
	}
	if res := a.Acquire(reqOn(thirdCard, "w2", 4, 1001)); res.State != "granted" {
		t.Fatalf("grant w2: %s", res.State)
	}

	rows, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("OpenLeases: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("open rows = %d, want 2 (%+v)", len(rows), rows)
	}
	byID := map[string]OpenLease{}
	for _, r := range rows {
		byID[r.LeaseID] = r
	}
	w1 := byID["w1"]
	if w1.Card != fixtureCard || w1.ActiveJobID != "job-w1" || w1.Priority != 2 {
		t.Errorf("w1 row = %+v, want the recorded card/job/priority", w1)
	}
	if !w1.OwnerProven {
		t.Errorf("w1 owner must be proven (PID 1000 + start-ticks match this cycle), got %+v", w1)
	}
	w2 := byID["w2"]
	if w2.Card != thirdCard || w2.ActiveJobID != "job-w2" || w2.Priority != 4 {
		t.Errorf("w2 row = %+v, want the recorded card/job/priority", w2)
	}
	if !w2.OwnerProven {
		t.Errorf("w2 owner must be proven, got %+v", w2)
	}
}

// TestStatusUnprovenOwnerIsFlaggedNeverHidden is the honesty negative: a row
// whose recorded owner identity no longer verifies (PID gone) is still
// reported — flagged owner_proven=false. Hiding it would fabricate idle.
func TestStatusUnprovenOwnerIsFlaggedNeverHidden(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("w1", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant: %s", res.State)
	}
	liv.markGone(1000)

	rows, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("OpenLeases: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("unproven row must still be reported, got %+v", rows)
	}
	if rows[0].OwnerProven {
		t.Fatalf("gone PID must read owner_proven=false, got %+v", rows[0])
	}
}

// TestStatusReusedPIDIsUnproven is the identity-match pair: a live PID with
// different start-ticks is a different process — never proven.
func TestStatusReusedPIDIsUnproven(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("w1", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant: %s", res.State)
	}
	liv.start[1000] = 5555 // PID reused by another process

	rows, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("OpenLeases: %v", err)
	}
	if len(rows) != 1 || rows[0].OwnerProven {
		t.Fatalf("reused PID must read one unproven row, got %+v", rows)
	}
}

// TestStatusReleasedAnchorIsNotAnOpenLease pins the open rule: a released
// lease's row persists as the flip-hold anchor (INV-arbiter-5) but is NOT an
// open lease — the exclusion is the rule, not row deletion (the durable row is
// asserted still present so the test cannot pass on a delete).
func TestStatusReleasedAnchorIsNotAnOpenLease(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("w1", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant: %s", res.State)
	}
	if res := a.Release(req("w1", 1, 1000)); res.State != "released" {
		t.Fatalf("release: %s", res.State)
	}

	rows, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("OpenLeases: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("released anchor is not an open lease, got %+v", rows)
	}
	// The row must still exist as the anchor: the read excluded it by RULE.
	if _, ok, err := a.store.ownerState("w1"); err != nil || !ok {
		t.Fatalf("released row must persist as the flip-hold anchor (ok=%v err=%v)", ok, err)
	}
}

// TestStatusEmptyStoreReadsEmptyAndReported is the valid-empty case: no rows
// reads as an empty list with no error (never "unreadable", never fabricated
// rows).
func TestStatusEmptyStoreReadsEmptyAndReported(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	rows, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("empty store must read cleanly: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("empty store read %d rows, want 0", len(rows))
	}
}
