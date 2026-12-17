package arbiter

import (
	"testing"
	"time"
)

//  / W1 count pin : the claimable view's flip
// aspect (claimableFlip) answered its demand-pressure question by asking the
// STORE for the card's waiting claims AGAIN — a second read of the set the
// view loop had just taken into the report (waitClaimsView) — and through
// the PURGING read variant (demandPressure -> waitClaims), so a display poll
// could delete the card's lapsed claim rows, fire the lapsed journal line
// (noteClaimLapsed) and the hold-ended wake (noteHoldEnded) from a read
// whose own contract (ClaimableAll's "purges no claims", this file) says
// otherwise. The view's claim set is filtered exactly like the fence read
// (waitClaimsView, INV-arbiter-11's same truth it enforces), so the
// predicate (demandPressureOf, restore.go) weighs the rows already in hand.
//
// The store counts waiting-claim reads in claimReads; this pin drives ONE
// ClaimableAll over a card that carries an open flip-hold (the aspect that
// needs the pressure answer) standing ONE live claim. The view loop itself
// reads each BOUNDED registry card's claims (fixtureCard and thirdCard —
// two reads), which is the baseline; the flip aspect must add none:
//
//   - AFTER: 2 — the view loop's own two registry-card reads, the flip
//     aspect reweighing its card's rows in memory.
//   - BEFORE: 3 — those two reads PLUS the flip aspect's store-backed
//     re-read of its own card (demandPressure's purging waitClaims).
//
// Count-based (not allocation or time based), so it holds under -race as
// well. The answer is unchanged: the standing claim still reports demand
// pressure (the hold may unlock early), and no lapsed row is deleted by the
// view. It fails on the old code, where the flip aspect asked the store
// again for a card's claims the view already held (3 reads, not 2).
func TestClaimableAllAnswersDemandPressureFromItsOwnClaims(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	// An open flip-hold (a released deferred-restore anchor, the persisted
	// state a real flip leaves) opens the flip aspect for the fixture card.
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)
	// A standing claim: the demand-pressure answer is true, and it is the
	// view loop's own row that must carry it.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:w", OwnerID: "w", ClientID: "w",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	base := a.store.claimReads.Load()

	all := a.ClaimableAll()
	rep, ok := all[fixtureCard]
	if !ok || !rep.Reported {
		t.Fatalf("ClaimableAll has no reported entry for the fixture card: %+v", all)
	}
	// The answer is unchanged: the open hold is active and the standing
	// claim reports demand pressure, from the view's own claim read.
	if rep.FlipHysteresis.State != StateActive || !rep.FlipHysteresis.DemandPressure {
		t.Fatalf("flip aspect = %+v, want active with demand pressure (the standing claim unlocks the hold early)", rep.FlipHysteresis)
	}
	// The reads: the view loop's two registry-card reads (fixtureCard,
	// secondCard), the flip aspect reweighing its card's rows in memory — not
	// a second store read of a set already in hand.
	if got := a.store.claimReads.Load() - base; got != 2 {
		t.Fatalf("one ClaimableAll made %d waiting-claim reads, want 2 (the view loop's own two registry-card reads, the flip aspect reweighing its card's rows in memory; the old code asked the store a third time for the flip card's claims)", got)
	}
	// The view's contract: no claim row was purged by the read (the old
	// path's read was the PURGING variant).
	if claims, err := a.store.waitClaims(fixtureCard, clk.now(), a.claimFresh(fixtureCard)); err != nil || len(claims) != 1 {
		t.Fatalf("the view's claim read left %d rows (err=%v), want 1 (the display path purges no claims)", len(claims), err)
	}
}
