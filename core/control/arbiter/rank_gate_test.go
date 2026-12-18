package arbiter

// THE RANK GATE: "a coder never yields to an external requester at the same
// priority." The rank model (rank = priority*10 + external*5, llmbatch.go) is
// enforced on the release-carry path but was NOT on the acquire/flip path: a
// unit-less (external) requester flipped the resident over a standing coder
// claim (a live incident: repeated external flips in 90 min while P1 coders
// queued; the coder escaped only via the 300 s turn bound). The resident is a
// readiness mechanism, not a flip-flop: with the queue non-empty the decision
// is priority + grace, not whoever's model is loaded.
//
// Two layers carry the law: the waiter bar (tieRefused) refuses an equal-band
// external over a FRESH coder claim with higher_priority_waiter (the incident's
// real shape — the queue keeps the coder's claim fresh), and the flip-path
// gate (externalFlipBlockedByStrongerClaim) is the backstop for a claim that
// reached the flip while standing.

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// coderClaimOnCard plants a standing coder queue claim on the fixture card —
// the live shape: the queue's own claim for a queued job, classified as a
// coder turn by the reporter the test installs.
func coderClaimOnCard(t *testing.T, a *Arbiter, job string, priority int) {
	t.Helper()
	queueWaits(t, a, job, "model-coding", priority)
}

// armedResidentBelowFloor is the flip's precondition: an armed resident holding
// the card below the VRAM floor (the resident_flip_test.go positive shape).
func armedResidentBelowFloor(t *testing.T, a *Arbiter, vr *fakeVram) {
	t.Helper()
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000 // below the 30000 card floor: the resident holds it
}

// TestRankGateRefusesAnEqualBandExternalOverACoderClaim is the incident's real
// shape: a FRESH P1 coder claim stands (the queue's own claim for the queued
// job) and a unit-less P1 (external) acquire must NOT take the card — the
// waiter bar refuses it higher_priority_waiter and the resident stays armed,
// the coder takes the card at its own dispatch (the rank law's hand-off).
func TestRankGateRefusesAnEqualBandExternalOverACoderClaim(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)
	coderClaimOnCard(t, a, "async-v1-coder", 1)

	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
	if res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the equal-band external over a fresh P1 coder claim = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	if res.Grant != nil {
		t.Fatalf("no stop decision may ship, got %+v", res.Grant)
	}
	if !a.residentArmed(fixtureCard) {
		t.Fatal("the resident must stay armed: the coder's claim holds the card")
	}

	// The rank law's hand-off: the coder's own job takes the card.
	coder := req("01b9d28f-coder", 1, 1000)
	coder.JobID = "async-v1-coder-next"
	if r := a.Acquire(coder); r.State != "granted" {
		t.Fatalf("the coder's own job = %q, want granted", r.State)
	}
}

// TestRankGatePredicateBarsAnEqualBandExternalOverACoderClaim is the flip-path
// gate's own contract: over a standing coder claim the gate reports blocked
// (rank 10 < external's 15), and over no claim or a non-coder claim it does not.
func TestRankGatePredicateBarsAnEqualBandExternalOverACoderClaim(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)

	ext := borrower("gpu-persona-a-0123456789ab", 1, 1001)
	if a.externalFlipBlockedByStrongerClaim(fixtureCard, ext, a.now()) {
		t.Fatal("with no claim standing the gate must not block")
	}
	coderClaimOnCard(t, a, "async-v1-coder", 1)
	if !a.externalFlipBlockedByStrongerClaim(fixtureCard, ext, a.now()) {
		t.Fatal("a standing P1 coder claim must bar the equal-band external flip")
	}
	// A non-coder managed claim (the batch's own next job) never bars it.
	a.SetCoderTurnReporter(func(string) bool { return false })
	if a.externalFlipBlockedByStrongerClaim(fixtureCard, ext, a.now()) {
		t.Fatal("a non-coder batch claim must not bar the external flip")
	}
}

// TestRankGateLetsAnEqualBandExternalFlipWithNoCoderClaim pins that the gate is
// rank-specific, not a blanket external bar: with no coder claim standing,
// the unit-less P1 acquire still flips (the resident's readiness hand-off is
// unchanged for a genuinely idle card).
func TestRankGateLetsAnEqualBandExternalFlipWithNoCoderClaim(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)

	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
	if res.State != "busy" {
		t.Fatalf("the flip's first step must answer busy (the instructed retry), got %q", res.State)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("with no coder claim the external flip must ship the resident's stop, got %+v", res.Grant)
	}
}

// TestRankGateLetsAStrongerExternalFlipOverAWeakerManagedClaim: a unit-less P1
// (external, rank 15) over a standing P2 coder claim (rank 20) is NOT barred —
// the external is strictly stronger, and the flip proceeds (the gate is
// strictly-stronger-only, like every other arbiter comparison).
func TestRankGateLetsAStrongerExternalFlipOverAWeakerManagedClaim(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)
	coderClaimOnCard(t, a, "async-v1-p2", 2)

	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
	if res.State != "busy" {
		t.Fatalf("the flip's first step must answer busy (the instructed retry), got %q", res.State)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the stronger external flip must ship the resident's stop, got %+v", res.Grant)
	}
}

// TestRankGateLeavesTheExternalClaimStanding pins INV-arbiter-11 at the bar:
// the refusal records the external's durable claim, so its wait age survives and
// the coder's boundary hand-off can see it.
func TestRankGateLeavesTheExternalClaimStanding(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)
	coderClaimOnCard(t, a, "async-v1-coder", 1)

	ext := borrower("gpu-persona-a-0123456789ab", 1, 1001)
	if res := a.Acquire(ext); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the bar refusal = state %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	claims, err := a.store.waitClaims(fixtureCard, a.now(), a.claimFresh(fixtureCard))
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	found := false
	for _, c := range claims {
		if c.OwnerID == ext.Owner && c.Unit == "" && !c.Withdrawn {
			found = true
		}
	}
	if !found {
		t.Fatal("the refusal must leave the external's claim standing (INV-arbiter-11)")
	}
}

// TestRankGateFailsClosedOnAnUnreadableClaimLedger pins the fail-closed law at
// the flip gate: a unit-less requester's flip is refused when the claim ledger
// cannot be read, not shipped on a guess — the same law as every other arbiter
// gate (helpers.go externalFlipBlockedByStrongerClaim: "An unreadable ledger
// fails closed (no flip on a guess)"). The failClaimReadOnce seam makes the
// next claim read answer an injected error.
func TestRankGateFailsClosedOnAnUnreadableClaimLedger(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	armedResidentBelowFloor(t, a, vr)

	ext := borrower("gpu-persona-a-0123456789ab", 1, 1001)
	// With a readable ledger and no coder claim, the gate does not block.
	if a.externalFlipBlockedByStrongerClaim(fixtureCard, ext, a.now()) {
		t.Fatal("with a readable ledger and no coder claim the gate must not block")
	}
	// With the claim read failing, the gate fails CLOSED: the flip is barred.
	a.store.failClaimReadOnce = true
	if !a.externalFlipBlockedByStrongerClaim(fixtureCard, ext, a.now()) {
		t.Fatal("an unreadable claim ledger must bar the external flip (fail closed, no flip on a guess)")
	}
}

// TestRankGateDoesNotBarABatchClaim pins the batch's own law: a NON-coder
// managed claim (the queue's next job of the batch's unit) is the batch's own
// demand — it never bars an external flip, coder or not (the batch keeps its
// card by not yielding it, llmbatch.go).
func TestRankGateDoesNotBarABatchClaim(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false }) // nothing is a coder turn
	armedResidentBelowFloor(t, a, vr)
	coderClaimOnCard(t, a, "render-next", 1)

	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("a non-coder batch claim must not bar the external flip, got %+v", res.Grant)
	}
}
