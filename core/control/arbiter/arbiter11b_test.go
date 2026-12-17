package arbiter

// INV-arbiter-11 clause suite, part b: the withdrawal/refresh clauses and the
// durable-write/death edges of the waiting claim ("borrowers refresh while
// waiting and withdraw on cancel; a claim disappears on verified owner death or
// explicit withdrawal; a live PID alone cannot keep a withdrawn claim alive").
// Part a (arbiter11_test.go) pins durability, the original wait age, expiry
// and grant-consumption. Both drive the public Acquire/Renew/Release surface.

import (
	"strings"
	"testing"
	"time"
)

// TestINV11RefreshRetargetsWaitStart is the POS for the refresh clause
// ("borrowers refresh while waiting"): a repeat refusal by the same client/job
// is a refresh — the claim's wait-start anchor is retargeted to the refresh
// instant (the current wait window's start) while created_at keeps the original
// arrival, and the refresh extends the claim's life under the refusal-freshness
// window. NEG: past its retargeted window the refreshed claim expires like any
// other (the un-refreshed expiry is TestINV11ClaimExpiresUnderFreshnessWindow).
func TestINV11RefreshRetargetsWaitStart(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w: still_expiring, got %q", res.State)
	}
	t0 := clk.now()
	clk.advance(30 * time.Second)
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w refresh: still_expiring, got %q", res.State)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil || len(claims) != 1 {
		t.Fatalf("one refreshed claim expected, got %d (err %v)", len(claims), err)
	}
	if !claims[0].WaitStart.Equal(t0.Add(30 * time.Second)) {
		t.Fatalf("refresh must retarget the wait-start anchor to the refresh instant %s, got %s", t0.Add(30*time.Second), claims[0].WaitStart)
	}
	if !claims[0].CreatedAt.Equal(t0) {
		t.Fatalf("refresh must keep the original arrival %s, got %s", t0, claims[0].CreatedAt)
	}
	// The refresh extends the claim's life: at t0+125 an un-refreshed claim
	// (window t0..t0+120) would be gone; the refreshed one lives to t0+150.
	clk.advance(95 * time.Second) // t0+125
	if claims, err := a.store.waitClaims(fixtureCard, clk.now(), 120*time.Second); err != nil || len(claims) != 1 {
		t.Fatalf("refreshed claim must outlive its original window, got %d (err %v)", len(claims), err)
	}
	// NEG: past its retargeted window the claim expires.
	clk.advance(30 * time.Second) // t0+155 > t0+150
	if claims, err := a.store.waitClaims(fixtureCard, clk.now(), 120*time.Second); err != nil || len(claims) != 0 {
		t.Fatalf("claim must expire past its retargeted window, got %d (err %v)", len(claims), err)
	}
}

// TestINV11HigherPriorityArrivalDoesNotEraseLowerClaim is the POS+NEG for "a
// brief higher-priority arrival does not erase a waiting lower-priority claim":
// the lower-priority claim survives the arrival with its original wait-start
// anchor, and each claim is keyed to its own (client, job).
func TestINV11HigherPriorityArrivalDoesNotEraseLowerClaim(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	// The lower-priority (P3) waiter is refused priority_low and claims at t0.
	if res := a.Acquire(req("low", 3, 1001)); res.State != refusalKindPriorityLow {
		t.Fatalf("low: priority_low, got %q", res.State)
	}
	t0 := clk.now()
	clk.advance(5 * time.Second)
	// The brief higher-priority (P1) arrival records its own claim.
	if res := a.Acquire(req("high", 1, 1002)); res.State != "yielded" {
		t.Fatalf("high: still_expiring, got %q", res.State)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil || len(claims) != 2 {
		t.Fatalf("both claims must coexist, got %d (err %v)", len(claims), err)
	}
	byOwner := map[string]waitClaim{}
	for _, c := range claims {
		byOwner[c.OwnerID] = c
	}
	if _, ok := byOwner["low"]; !ok {
		t.Fatalf("the lower-priority claim was erased by the higher-priority arrival: %+v", claims)
	}
	if !byOwner["low"].WaitStart.Equal(t0) {
		t.Fatalf("the lower-priority claim must retain its wait anchor %s, got %s", t0, byOwner["low"].WaitStart)
	}
	if !byOwner["high"].WaitStart.Equal(t0.Add(5 * time.Second)) {
		t.Fatalf("the arrival's own claim anchors at its arrival %s, got %s", t0.Add(5*time.Second), byOwner["high"].WaitStart)
	}
}

// TestINV11WithdrawOnCancelRemovesClaim is the withdraw clause ("borrowers ...
// withdraw on cancel"): Release by a waiting claimant (no lease) withdraws its
// claim, which stops being demand everywhere. NEG: a repeated cancel finds
// nothing to withdraw, and another claimant's claim is untouched.
func TestINV11WithdrawOnCancelRemovesClaim(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w: still_expiring, got %q", res.State)
	}
	// An unrelated lower-priority claimant (its claim must survive w's cancel).
	if res := a.Acquire(req("w2", 3, 1002)); res.State != refusalKindPriorityLow {
		t.Fatalf("w2: priority_low, got %q", res.State)
	}
	// POS before: the holder's Renew reports the fresh P1 demand.
	if res := a.Renew(req("holder", 2, 1000)); !res.Yielded || res.YieldPriority != 1 {
		t.Fatalf("holder Renew must yield to the waiting P1 demand, got %+v", res)
	}
	// The borrower cancels its wait: Release with no lease withdraws the claim.
	if res := a.Release(req("w", 1, 1001)); res.State != "released" {
		t.Fatalf("claimant cancel must withdraw the claim (released), got %q", res.State)
	}
	// The withdrawn claim is not demand anywhere: the holder's Renew no longer
	// yields to it (w2 is P3 — never a stronger demand).
	if res := a.Renew(req("holder", 2, 1000)); res.Yielded {
		t.Fatalf("a withdrawn claim is not demand, got yield=%v", res.Yielded)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	byOwner := map[string]waitClaim{}
	for _, c := range claims {
		byOwner[c.OwnerID] = c
	}
	if c, ok := byOwner["w"]; !ok || !c.Withdrawn {
		t.Fatalf("w's claim must remain as the withdrawal record (withdrawn), got %+v", claims)
	}
	// NEG: the unrelated claimant's claim is untouched (a withdrawal, like a
	// grant, applies only to its own matching client/job claim) — and while it
	// waits it is still cooloff evidence.
	if c, ok := byOwner["w2"]; !ok || c.Withdrawn {
		t.Fatalf("w2's claim must survive w's cancel, got %+v", claims)
	}
	if rep := a.Claimable(fixtureCard); rep.Cooloff.State != StateActive {
		t.Fatalf("w2's live claim is still cooloff evidence, got %+v", rep.Cooloff)
	}
	// NEG: a repeated cancel finds nothing to withdraw.
	if res := a.Release(req("w", 1, 1001)); res.State != refusalKindNotReady {
		t.Fatalf("repeated cancel must be not_ready, got %q", res.State)
	}
	// Once every claimant has cancelled, nothing is refusing: the cooloff
	// reads none — a reported absence, not "no data".
	if res := a.Release(req("w2", 3, 1002)); res.State != "released" {
		t.Fatalf("w2 cancel must withdraw its claim (released), got %q", res.State)
	}
	if rep := a.Claimable(fixtureCard); rep.Cooloff.State != StateNone {
		t.Fatalf("all-withdrawn cooloff = %+v, want none (nothing is refusing)", rep.Cooloff)
	}
}

// TestINV11WithdrawnClaimNotResurrectedByLivePID pins "a live PID alone cannot
// keep a withdrawn claim alive": after the cancel the owner's process is still
// live and its stale refresh loop keeps re-requesting the same (client, job) —
// the ordinary card-state refusal comes back, but the withdrawn claim is never
// revived (not by liveness, not by the refresh).
func TestINV11WithdrawnClaimNotResurrectedByLivePID(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w: still_expiring, got %q", res.State)
	}
	t0 := clk.now()
	if res := a.Release(req("w", 1, 1001)); res.State != "released" {
		t.Fatalf("cancel: released, got %q", res.State)
	}
	// The owner's PID is still live (the liveness source still verifies 1001).
	if _, err := a.liveness.StartTicks(1001); err != nil {
		t.Fatalf("test precondition: pid 1001 must be live: %v", err)
	}
	clk.advance(10 * time.Second)
	// The stale refresh loop: same client/job, live process, ordinary refusal.
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("w refresh: still_expiring, got %q", res.State)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	found := false
	for _, c := range claims {
		if c.OwnerID != "w" {
			continue
		}
		found = true
		if !c.Withdrawn {
			t.Fatalf("a withdrawn claim was resurrected by the owner's live refresh: %+v", c)
		}
		if !c.WaitStart.Equal(t0) {
			t.Fatalf("a refresh must not touch a withdrawn claim's anchor %s, got %s", t0, c.WaitStart)
		}
	}
	if !found {
		t.Fatalf("the withdrawal record must remain: %+v", claims)
	}
	if rep := a.Claimable(fixtureCard); rep.Cooloff.State != StateNone {
		t.Fatalf("withdrawn-claim cooloff = %+v, want none", rep.Cooloff)
	}
	if res := a.Renew(req("holder", 2, 1000)); res.Yielded {
		t.Fatalf("a withdrawn claim is not demand despite its live PID, got yield=%v", res.Yielded)
	}
}

// TestINV11ClaimWriteFailureFailsClosed proves the durable claim write is never
// swallowed (failures.md Root 4/11): when the insert fails, the refusal fails
// closed with a NAMED error instead of the transient bucket the wire taxonomy
// reads as "your claim is durable". NEG: the same flow on a healthy store
// records the claim and answers the ordinary card-state refusal.
func TestINV11ClaimWriteFailureFailsClosed(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	// NEG contrast: a healthy store records the claim and answers the ordinary
	// card-state refusal.
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("healthy-store refusal: still_expiring, got %q", res.State)
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 1 {
		t.Fatalf("one durable claim expected after the refusal, got %d", len(claims))
	}
	// Break only the durable claim table (lease rows stay readable, so the
	// decision itself still runs and reaches the refusal path).
	if _, err := a.store.db.Exec(`DROP TABLE wait_claims`); err != nil {
		t.Fatalf("drop wait_claims: %v", err)
	}
	res := a.Acquire(req("w", 1, 1001))
	if res.State != refusalKindOther {
		t.Fatalf("claim-write failure must fail closed with %q, got %q (refusal=%+v)", refusalKindOther, res.State, res.Refusal)
	}
	if res.Refusal == nil || !strings.Contains(res.Refusal.Message, "waiting claim not durable") {
		t.Fatalf("the named refusal must report the failed claim write, got %+v", res.Refusal)
	}
}

// TestINV11ClaimDisappearsOnVerifiedOwnerDeath is the death clause: a claim
// disappears when its owner is verified dead (INV-arbiter-1: the recorded
// identity no longer matches the live process) and reaped. NEG: while the
// owner is live its claim persists across the same decision cycles.
func TestINV11ClaimDisappearsOnVerifiedOwnerDeath(t *testing.T) {
	a, clk, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000
	// x holds the third card and waits (and claims) on the fixture card.
	if res := a.Acquire(reqOn(thirdCard, "x", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant x on thirdCard: %v", res.State)
	}
	if res := a.Acquire(req("holder", 2, 1001)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(reqOn(fixtureCard, "x", 1, 1000)); res.State != refusalKindPriorityLow {
		t.Fatalf("x on fixtureCard: priority_low (its own row's priority applies), got %q", res.State)
	}
	// NEG: while x is live its claim persists.
	claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if len(claims) != 1 || claims[0].OwnerID != "x" {
		t.Fatalf("x's claim must persist while x is live, got %+v", claims)
	}
	// x dies; the next third-card cycle reaps it with a drain proof, and the
	// reap removes its durable claim everywhere.
	a.liveness.(*fakeLiveness).markGone(1000)
	if res := a.Acquire(reqOn(thirdCard, "y", 1, 1002)); res.State != "granted" {
		t.Fatalf("y must win thirdCard after x is reaped, got %q", res.State)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	for _, c := range claims {
		if c.OwnerID == "x" {
			t.Fatalf("x's claim must disappear on verified owner death, got %+v", c)
		}
	}
}
