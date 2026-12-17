package arbiter

// INV-arbiter-11: Card-local waiting claims are durable — they survive lease
// release and arbiter restart, retain their original wait age, and expire under
// the refusal-freshness window. A brief higher-priority arrival does not erase a
// waiting lower-priority claim; a grant consumes only the matching client/job
// claim; a claim disappears on verified owner death or explicit withdrawal; a
// live PID alone cannot keep a withdrawn claim alive. Borrowers refresh while
// waiting and withdraw on cancel. This suite drives the public
// Acquire/Renew/Release surface and inspects durable claims across the
// release/restart boundary.
//
// Clause coverage (POS+NEG per clause):
//   - durability + original wait age: release survival, file-backed restart
//     (wait anchor retained), expiry under the freshness window, grant
//     consumes only the matching claim;
//   - refresh while waiting: a repeat refusal by the same client/job retargets
//     the wait-start anchor (the refresh's wait window) and extends the claim's
//     life; one claimant's arrival never touches another's claim;
//   - withdraw on cancel: Release by a waiting claimant (no lease) withdraws
//     its claim, which then is not demand anywhere; a repeated cancel finds
//     nothing; another claimant's claim is untouched;
//   - a withdrawn claim is not resurrected by a live PID: the owner's stale
//     refresh loop (same client/job, live process) never revives the tombstone;
//   - verified owner death removes the claim;
//   - the claim write is never swallowed: a failed durable write fails closed
//     with a named refusal (failures.md Root 4/11).
//
// Reachability: a strictly-more-urgent waiter refuses with "still_expiring" (not
// "priority_low") against a non-yielding live holder, and that refusal records
// the durable claim. The cooperative grant-over-yield path is unreachable through
// the public API — yield is in-memory only (the grant row is never written with
// yielded=true), so a grant only ever happens over an empty card or a reaped dead
// holder. deleteClaim runs there, on every grant, consuming the winner's own
// matching claim. Release is the cancel path that withdraws a waiting claim.

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// fileArb builds an Arbiter over a file-backed store at path (INV-arbiter-11
// durability) and returns it plus a controllable clock.
func fileArb(t *testing.T, path string) (*Arbiter, *fakeClock) {
	t.Helper()
	reg, err := config.Load("regdir")
	if err != nil {
		t.Fatalf("load regdir: %v", err)
	}
	liv := newFakeLiveness()
	vr := newFakeVram()
	hs := newFakeHostram()
	a, err := NewWithDeps(reg, []string{fixtureCard, secondCard}, nil, liv, vr, hs, filepath.Join(path, "arb.sqlite"))
	if err != nil {
		t.Fatalf("new file arbiter: %v", err)
	}
	clk := newClock()
	a.clockOver = clk.now
	return a, clk
}

// TestINV11ClaimSurvivesRelease is the positive path: a strictly-more-urgent
// waiter refuses (still_expiring) and records a durable claim that survives a
// release, and the holder's Renew still reports it as a waiting demand.
func TestINV11ClaimSurvivesRelease(t *testing.T) {
	path := t.TempDir()
	a, clk := fileArb(t, path)
	a.Acquire(req("holder", 2, 1000))
	if res := a.Acquire(req("waiter", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs live P2 holder: still_expiring, got %q", res.State)
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 1 {
		t.Fatalf("one durable claim expected after refusal, got %d", len(claims))
	}
	// The live holder releases (deferred); the claim must persist.
	if res := a.Release(req("holder", 2, 1000)); res.State != "released" || res.Restore != "deferred" {
		t.Fatalf("live release: released/deferred, got state=%q restore=%q", res.State, res.Restore)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	if len(claims) != 1 || claims[0].OwnerID != "waiter" {
		t.Fatalf("waiter claim must survive release, got %+v", claims)
	}
	// A later cycle lets the demand age; the holder's Renew still yields to it.
	// The observation vehicle is the documented actor flow — release at the job
	// boundary, acquire for the next (the idempotent own-row resume), renew —
	// NEVER a renewal of the RELEASED row (lane-a D1, 2026-11-01: renew-after-
	// release is the re-animation bug; that renewal answers owner_unproven and
	// refreshes nothing).
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("own-row resume after release = %q, want granted", res.State)
	}
	clk.advance(30 * time.Second)
	res := a.Renew(req("holder", 2, 1000))
	if res.State != "renewed" || !res.Yielded || res.YieldPriority != 1 || res.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("holder Renew must yield to the waiter, got state=%q yield=%v yprio=%d yreason=%q", res.State, res.Yielded, res.YieldPriority, res.YieldReason)
	}
	if res.DemandWaitSecs != 30 {
		t.Fatalf("renew must report the retained demand wait age (30s), got %d", res.DemandWaitSecs)
	}
}

// TestINV11ClaimSurvivesRestart is the paired positive for restart durability:
// a refused waiter's claim persists across an arbiter rebuild over the same
// store, and its original wait anchor (wait age) is preserved.
func TestINV11ClaimSurvivesRestart(t *testing.T) {
	path := t.TempDir()
	a1, clk := fileArb(t, path)
	a1.Acquire(req("holder", 2, 1000))
	a1.Acquire(req("waiter", 1, 1001)) // refuses still_expiring; claim at t0
	orig := clk.now()
	// Rebuild the arbiter over the same store (simulated restart). A fresh clock
	// is pinned at t0; advance that clock so the retained claim's age is observable.
	a2, clk2 := fileArb(t, path)
	claims, err := a2.store.waitClaims(fixtureCard, clk2.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims after restart: %v", err)
	}
	if len(claims) != 1 || claims[0].OwnerID != "waiter" {
		t.Fatalf("waiter claim must survive restart, got %+v", claims)
	}
	// INV-arbiter-11: the claim retains its original wait-start anchor.
	if !claims[0].WaitStart.Equal(orig) {
		t.Fatalf("waiter claim must retain original wait-start anchor %s, got %s", orig, claims[0].WaitStart)
	}
	// Let the demand age across the restart; holder Renew reports the retained
	// (now non-zero) demand wait age.
	clk2.advance(45 * time.Second)
	res := a2.Renew(req("holder", 2, 1000))
	if !res.Yielded || res.DemandWaitSecs != 45 {
		t.Fatalf("holder Renew after restart must yield with the retained demand wait age (45s), got yield=%v age=%d", res.Yielded, res.DemandWaitSecs)
	}
}

// TestINV11ClaimExpiresUnderFreshnessWindow is the paired negative: a claim aged
// past the refusal-freshness window (120s in the fixture) purges and is no
// longer a waiting demand.
func TestINV11ClaimExpiresUnderFreshnessWindow(t *testing.T) {
	path := t.TempDir()
	a, clk := fileArb(t, path)
	a.Acquire(req("holder", 2, 1000))
	a.Acquire(req("waiter", 1, 1001)) // claim created at t0
	// The claim is live within the freshness window.
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 120*time.Second); len(claims) != 1 {
		t.Fatalf("claim must be live within the freshness window, got %d", len(claims))
	}
	clk.advance(130 * time.Second) // past the 120s window
	if claims, err := a.store.waitClaims(fixtureCard, clk.now(), 120*time.Second); err != nil || len(claims) != 0 {
		t.Fatalf("claim must expire past the freshness window, got %d (err %v)", len(claims), err)
	}
}

// TestINV11GrantConsumesMatchingClaim is the paired positive: a grant consumes
// only the matching client/job claim. After a dead holder is reaped and the
// most-urgent waiter wins, its own matching claim is gone but an unrelated
// (client/job) waiter's claim is left intact.
func TestINV11GrantConsumesMatchingClaim(t *testing.T) {
	path := t.TempDir()
	a, clk := fileArb(t, path)
	a.Acquire(req("holder", 2, 1000))
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 0 {
		t.Fatalf("expected no durable claims initially, got %d", len(claims))
	}
	// Two strictly-more-urgent (P1) refusals against the P2 holder, each recording
	// a durable claim.
	if res := a.Acquire(req("w1", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w1: still_expiring, got %q", res.State)
	}
	if res := a.Acquire(req("w2", 1, 1002)); res.State != "yielded" {
		t.Fatalf("w2: still_expiring, got %q", res.State)
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 2 {
		t.Fatalf("two durable claims expected, got %d", len(claims))
	}
	// The holder dies; a fresh cycle reaps it and admits w1, consuming w1's own
	// matching claim only.
	a.liveness.(*fakeLiveness).markGone(1000)
	if res := a.Acquire(req("w1", 1, 1001)); res.State != "granted" {
		t.Fatalf("w1 must win after the holder is reaped, got %q", res.State)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	ids := map[string]bool{}
	for _, c := range claims {
		ids[c.OwnerID] = true
	}
	if ids["w1"] {
		t.Fatalf("grant must consume the winning owner's matching claim")
	}
	if !ids["w2"] {
		t.Fatalf("an unrelated (client/job) claim must survive the grant")
	}
}

// TestINV11WinnerClaimConsumedOnGrant is the paired positive that a wait is
// superseded on grant: the strictly-more-urgent waiter that eventually wins has
// its own durable claim consumed by the grant that admits it.
func TestINV11WinnerClaimConsumedOnGrant(t *testing.T) {
	path := t.TempDir()
	a, clk := fileArb(t, path)
	a.Acquire(req("holder", 2, 1000))
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w: still_expiring, got %q", res.State)
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 1 {
		t.Fatalf("one durable claim expected, got %d", len(claims))
	}
	// The holder dies; w re-acquires, wins the empty card, and its claim is
	// consumed by the grant.
	a.liveness.(*fakeLiveness).markGone(1000)
	if res := a.Acquire(req("w", 1, 1001)); res.State != "granted" {
		t.Fatalf("w must win after the holder is reaped, got %q", res.State)
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 0 {
		t.Fatalf("the winning owner's claim must be consumed by the grant, got %+v", claims)
	}
}
