package arbiter

// recordinvalid_test.go: review 2026-12-11 blocker 4 — a refused grant
// erases NO prior obligation (docs/reviews/2026-12-11-core-review.md §4:
// "Refusing an invalid grant can erase an existing restore obligation").
//
// The grant's runtime decision record is built and validated ONCE, before the
// first handoff mutation: a refusal (runtime_record_invalid) erases nothing —
// the owed restore, the batch-leaver mark, the flip anchor and the waiter's
// claim all stand — and a failed persist rolls the grant's own in-memory
// handoff back while an independent, proven dead-holder cleanup stands.
//
// Mutation notes: reordering the record build/validation AFTER the handoff
// mutations (the old order: delete(pendingRestore)/clearBatchLeaver at
// grant.go before the invalid-record refusal) turns these red.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// noResidentRegistry builds the grantfit_test.go invalid-record registry shape:
// the fixture card with NO resident_lane/resident_model_key, so a plain-start
// record's runtime identity cannot be minted and the grant path answers the
// named refusal (parent ruling: an external lease on such a card is STILL
// refused — the start authority would carry no start path).
func noResidentRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	if raw, err := os.ReadFile(filepath.Join("regdir", "personas.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "personas.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join("regdir", "models.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "models.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cards := `{
  "cards": [
    {"uuid": "` + fixtureCard + `", "bdf": "00000000:03:00.0",
     "vram_floor_mb": 1000, "resident_lane": "model-coding",
     "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
     "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200}
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(cards), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return reg
}

// noResidentArb builds the arbiter over the no-resident registry with a
// file-backed store (the reopen case needs durable rows).
func noResidentArb(t *testing.T) (*Arbiter, string) {
	t.Helper()
	reg := noResidentRegistry(t)
	vr := newFakeVram()
	vr.free[fixtureCard] = 40000
	dir := t.TempDir()
	a, err := NewWithDeps(reg, []string{fixtureCard}, nil, newFakeLiveness(), vr, newRegistryHostram(reg), filepath.Join(dir, "arbiter.sqlite3"))
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	return a, filepath.Join(dir, "arbiter.sqlite3")
}

func reopenNoResidentArb(t *testing.T, path string) *Arbiter {
	t.Helper()
	reg := noResidentRegistry(t)
	vr := newFakeVram()
	vr.free[fixtureCard] = 40000
	a, err := NewWithDeps(reg, []string{fixtureCard}, nil, newFakeLiveness(), vr, newRegistryHostram(reg), path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	return a
}

// seedObligations leaves the durable restore debt standing exactly like a
// flip-debt holder's release does: a RELEASED row carrying a non-zero
// flipAnchorTS, the in-memory owed restore, the batch-leaver mark and a
// durable waiter claim.
func seedObligations(t *testing.T, a *Arbiter, clk *fakeClock) {
	t.Helper()
	// The released restore-debt row (INV-arbiter-5): the durable obligation the
	// refused grant must not destroy. Its shape is the retained one — claimed
	// owner identity verifying live (PID 1000, fresh heartbeat), TTL unexpired,
	// NO flip-hold window: the hold's unlock rule reaps a released row the
	// moment a waiting claim stands (demand pressure unlocks the hold,
	// applyFlipHoldUnlock), and that reap is the release-side restore handoff
	// (the debt stays owed through pendingRestore), not the grant refusal's
	// erasure. A zero-hold row reaches the grant path intact as the released
	// winner — the shape the review's seed produces once the claim stands.
	rowID := "gpu-flip-debtor"
	now := clk.now()
	if err := a.store.insert(&holder{
		id:                rowID,
		card:              fixtureCard,
		phase:             LeasePhaseActive,
		priority:          2,
		start:             now.Add(-time.Minute),
		expiry:            now.Add(14 * time.Minute),
		lastHB:            now,
		released:          true,
		flipAnchorTS:      now.Add(-time.Hour),
		claimedPID:        1000,
		claimedStartTicks: 999,
	}, fixtureCard); err != nil {
		t.Fatalf("seed released row: %v", err)
	}
	a.notePendingRestore(fixtureCard, rowID, now.Add(-time.Hour))
	a.noteBatchLeaver(fixtureCard, rowID)
	// The waiter's durable claim is seeded LAST so the seed itself leaves the
	// row on the card for the grant path to read as the released winner.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   claimID("gpu-waiter", "job-waiter"),
		OwnerID:   "gpu-waiter",
		ClientID:  "gpu-waiter",
		JobID:     "job-waiter",
		Priority:  3,
		CreatedAt: now,
		WaitStart: now,
	}); err != nil {
		t.Fatalf("seed waiter claim: %v", err)
	}
}

func rowExists(t *testing.T, a *Arbiter, id string) bool {
	t.Helper()
	_, ok, err := a.store.ownerState(id)
	if err != nil {
		t.Fatalf("ownerState(%s): %v", id, err)
	}
	return ok
}

func claimStands(t *testing.T, a *Arbiter, clk *fakeClock, owner, job string) bool {
	t.Helper()
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), a.claimFresh(fixtureCard))
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	for _, c := range claims {
		if c.OwnerID == owner && c.JobID == job && !c.Withdrawn {
			return true
		}
	}
	return false
}

// TestInvalidGrantRefusalPreservesPriorState is the blocker's acceptance test:
// an invalid-grant refusal on the no-resident registry erases NO prior
// obligation — the owed restore, the batch-leaver mark, the released restore-
// debt row and the waiter's durable claim all stand, and the refusal survives
// an arbiter reopen over the same store (the in-memory maps legitimately reset;
// the durable obligations are what must survive).
func TestInvalidGrantRefusalPreservesPriorState(t *testing.T) {
	t.Parallel()
	a, path := noResidentArb(t)
	clk := newClock()
	a.clockOver = clk.now
	seedObligations(t, a, clk)

	req := render(fixtureCard, "gpu-nosuchresid", "probe", 2, 0)
	req.HostRAMBytes = 0
	res := a.Acquire(req)
	if res.State == "granted" {
		t.Fatalf("a grant whose record cannot be completed answered granted, grant=%+v", res.Grant)
	}
	if res.Refusal == nil || !strings.Contains(res.Refusal.Message, "runtime_record_invalid") {
		t.Fatalf("the refusal must name runtime_record_invalid, got %+v", res.Refusal)
	}
	// The refusal erases nothing (the blocker's whole point):
	if a.pendingRestore[fixtureCard] == "" {
		t.Fatalf("the refused grant erased the owed restore: pendingRestore[%s] = %q", fixtureCard, a.pendingRestore[fixtureCard])
	}
	if a.batchLeaver[fixtureCard] == "" {
		t.Fatalf("the refused grant erased the batch-leaver mark: batchLeaver[%s] = %q", fixtureCard, a.batchLeaver[fixtureCard])
	}
	if !rowExists(t, a, "gpu-flip-debtor") {
		t.Fatalf("the refused grant destroyed the released restore-debt row")
	}
	if rowExists(t, a, req.Owner) {
		t.Fatalf("the refused grant left a lease row behind for %q", req.Owner)
	}
	if !claimStands(t, a, clk, "gpu-waiter", "job-waiter") {
		t.Fatalf("the refused grant erased the waiter's durable claim")
	}

	// Reopen over the same store: the in-memory maps legitimately reset; the
	// durable obligations — the released row, the waiter's claim, the absence
	// of a new lease row — are what survive, and the grant is refused again
	// the same way (never answered by a lease the first refusal left behind).
	a2 := reopenNoResidentArb(t, path)
	clk2 := newClock()
	a2.clockOver = clk2.now
	if _, ok, err := a2.store.ownerState("gpu-flip-debtor"); err != nil || !ok {
		t.Fatalf("the released restore-debt row did not survive the reopen (ok=%v err=%v)", ok, err)
	}
	if !claimStands(t, a2, clk2, "gpu-waiter", "job-waiter") {
		t.Fatalf("the waiter's durable claim did not survive the reopen")
	}
	res2 := a2.Acquire(req)
	if res2.State == "granted" {
		t.Fatalf("the refused grant left a row behind: a second ask answered granted, grant=%+v", res2.Grant)
	}
	if res2.Refusal == nil || !strings.Contains(res2.Refusal.Message, "runtime_record_invalid") {
		t.Fatalf("the reopened ask must name runtime_record_invalid too, got %+v", res2.Refusal)
	}
}

// TestInvalidGrantStoreFailureErasesNothing is the atomic-persist case: on a
// VALID registry a valid grant whose store insert fails erases nothing — the
// owed restore, the batch-leaver mark, the flip anchor, the released row and
// the waiter's claim all stand — and with the fault cleared the same grant
// completes the handoff (the pending restore superseded by the new grant per
// INV-arbiter-5, the batch-leaver mark cleared, the released row reaped, the
// new row present).
func TestInvalidGrantStoreFailureErasesNothing(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	seedObligations(t, a, clk)
	flipSnap := a.flips[fixtureCard]

	req := req("gpu-freshowner", 2, 1000) // a fresh owner: no prior row
	req.Unit = ""                          // external: no residency to inherit
	a.store.failInsertOnce = true
	res := a.Acquire(req)
	if res.State == "granted" {
		t.Fatalf("the store fault did not reach the insert: granted, grant=%+v", res.Grant)
	}
	if res.Refusal == nil || !strings.Contains(res.Refusal.Message, "store write failed") {
		t.Fatalf("the refusal must name store write failed, got %+v", res.Refusal)
	}
	// Every prior state stands after the failed persist:
	if a.pendingRestore[fixtureCard] == "" {
		t.Fatalf("the failed persist erased the owed restore")
	}
	if a.batchLeaver[fixtureCard] == "" {
		t.Fatalf("the failed persist erased the batch-leaver mark")
	}
	if a.flips[fixtureCard] != flipSnap {
		t.Fatalf("the failed persist changed the flip anchor (snap=%v now=%v)", flipSnap, a.flips[fixtureCard])
	}
	if !rowExists(t, a, "gpu-flip-debtor") {
		t.Fatalf("the failed persist destroyed the released restore-debt row")
	}
	if rowExists(t, a, req.Owner) {
		t.Fatalf("the failed persist left a lease row behind for %q", req.Owner)
	}
	if !claimStands(t, a, clk, "gpu-waiter", "job-waiter") {
		t.Fatalf("the failed persist erased the waiter's durable claim")
	}

	// Clear the fault: the same grant now completes the handoff.
	a.store.failInsertOnce = false
	res = a.Acquire(req)
	if res.State != "granted" {
		t.Fatalf("the retry after the fault cleared = %q (%+v), want granted", res.State, res.Refusal)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart {
		t.Fatalf("the retry must carry the same validated start record, got %+v", res.Grant)
	}
	// The handoff completed: the new grant family stands, the batch-leaver
	// mark is cleared, the new row is present. The released row's removal here
	// is the released-row path's post-grant reap (grant.go's F3 rule: reap only
	// once the grant is durable) — the debt it carried was re-noted there
	// (notePendingRestore), so it rides the card's restore grace, not the
	// grant's handoff.
	if a.batchLeaver[fixtureCard] != "" {
		t.Fatalf("the completed handoff must clear the batch-leaver mark, got %q", a.batchLeaver[fixtureCard])
	}
	if !rowExists(t, a, req.Owner) {
		t.Fatalf("the completed handoff must leave the new lease row")
	}
	// The new grant's own family: the start record the retry carries (the
	// same validated record the refusal path would have refused).
	if res.Grant == nil || res.Grant.Runtime == "" {
		t.Fatalf("the completed handoff must carry the grant's start record, got %+v", res.Grant)
	}
}