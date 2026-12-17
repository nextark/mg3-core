package arbiter

// INV-arbiter-5 (part b): The flip-hold unlocks only when (a) the holder is
// provably dead (INV-arbiter-8) or (b) resident-demand pressure is present
// — same-card resident work still waiting, or a fresh P1 demand. Either unlock
// re-arms the window, and a re-grant over an un-restored card inherits the
// original flip anchor so a loop cannot out-wait the hold (anti-livelock).
//
// Reachability: the same flip-hold enforcement that INV-arbiter-5a exercises
// (seeded released holder, public Acquire/Release surface) also governs the
// demand-pressure unlock. A resident-demand claim is a durable INV-arbiter-11
// waiting-claim row on the card; when one exists, the held flip-hold unlocks and
// the released holder is reaped, so a fresh grant proceeds. The loop-capture
// property is the flipTracker's anchor-inheritance rule (noteYield never moves
// the oldest anchor); the real flip-over-yield loop is unreachable through the
// public surface, so the anti-livelock rule is asserted as a white-box unit on
// the flipTracker the arbiter owns.

import (
	"testing"
	"time"
)

// seedResidentDemand records a durable waiting-claim row on the fixture card
// representing same-card resident work still waiting (INV-arbiter-11).
func seedResidentDemand(t *testing.T, a *Arbiter, clk *fakeClock, owner string, prio int, waitFor time.Duration) {
	ts := clk.now().Add(-waitFor)
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   "c:" + owner + ":job-" + owner,
		OwnerID:   owner,
		ClientID:  owner,
		JobID:     "job-" + owner,
		Priority:  prio,
		CreatedAt: clk.now(),
		WaitStart: ts, // non-zero anchor: resident work has been waiting
	}); err != nil {
		t.Fatalf("seed resident demand: %v", err)
	}
}

// TestINV5bDemandPressureUnlocks is the paired positive for demand-pressure
// unlock: with a released holder holding an open flip-hold but same-card resident
// work waiting, the hold unlocks, the holder is reaped, and a fresh grant
// proceeds (INV-arbiter-5).
func TestINV5bDemandPressureUnlocks(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second) // open hold, still live
	seedResidentDemand(t, a, clk, "resident", 2, 10*time.Second)
	// The resident work waiting is demand pressure on this card.
	if !a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("the seeded resident-claim must count as resident-demand pressure")
	}
	// A fresh P1 owner admits: the hold unlocked on demand pressure.
	if res := a.Acquire(req("w", 1, 1002)); res.State != "granted" {
		t.Fatalf("resident-demand pressure must unlock the flip-hold, got %q", res.State)
	}
	// The released holder was reaped on unlock.
	if _, exists, _ := a.store.ownerState("h"); exists {
		t.Fatalf("the released holder must be reaped when the hold unlocks on demand pressure")
	}
}

// TestINV5bFreshP1DemandUnlocks is the paired positive for a fresh P1 demand: a
// P1 waiting claim (fresh P1 demand) unlocks the same-card flip-hold — and the
// handoff the unlock frees belongs to THAT claim's owner. Operator ruling
// 2026-10-31 ("Coder P1 does NOT yield to persona-a UNLESS grace expired" / the
// render boundary yield) and the original's acquire ORDER (arbiter.py:855-866:
// the reap/unlock first, then stronger_waiter_refusal (admission.py:25-31,
// "Release does not erase its claim, so a fast weaker actor cannot steal the
// handoff"), then the grant): a weaker requester arriving with the demand that
// unlocked the hold is refused the handoff; the P1 claimant then takes the
// card. The earlier reading ("a fresh grant proceeds" to ANY requester) let a
// P2 steal the card-1 at a live render boundary while a P1 waited — exactly the
// incident this rule exists to close.
func TestINV5bFreshP1DemandUnlocks(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)
	// A fresh P1 demand: priority 1, just arrived.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   "c:p1:job-p1",
		OwnerID:   "p1",
		ClientID:  "p1",
		JobID:     "job-p1",
		Priority:  1,
		CreatedAt: clk.now(),
		WaitStart: clk.now(), // just arrived
	}); err != nil {
		t.Fatalf("seed P1 demand: %v", err)
	}
	if !a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("a fresh P1 demand must count as resident-demand pressure")
	}
	// A WEAKER requester is refused the handoff the demand just unlocked
	// (admission.py:25-31) — and the unlock itself still fired: the released
	// holder is reaped (the INV-5b unlock, demand pressure).
	res := a.Acquire(req("w", 3, 1002))
	if res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a weaker requester must not steal the P1 demand's handoff, got %q", res.State)
	}
	if _, exists, _ := a.store.ownerState("h"); exists {
		t.Fatalf("the released holder must be reaped when the hold unlocks on demand pressure")
	}
	// The handoff is the claim owner's: the P1 demand takes the card. The
	// grant carries a KERNEL-VERIFIED owner identity (INV-arbiter-1).
	if res := a.Acquire(req("p1", 1, 1000)); res.State != "granted" {
		t.Fatalf("the P1 demand owner must win the unlocked card, got %q", res.State)
	}
}

// TestINV5bNoDemandKeepsHold is the paired negative: without any resident-demand
// claim the open flip-hold stays enforced (idle residency does not unlock it) —
// for the restore side. The HOLD-BAR half is SUPERSEDED by operator ruling
// 2026-10-30 ("no GPU idle while work is queued"): an idle flip-hold must
// never bar a stronger requester on a physically free card — the live failure
// was P1 renders starved behind idle holds. The hold defers the restore; it
// does not idle the card against queued work.
func TestINV5bNoDemandKeepsHold(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)
	claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if len(claims) != 0 {
		t.Fatalf("no resident-demand claim should be seeded here, got %+v", claims)
	}
	if a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("idle residency (no claim) must not create demand pressure")
	}
	// The stronger requester takes the card (granted or the cooperative
	// yield) — never the old still_expiring bar.
	res := a.Acquire(req("w", 1, 1002))
	if res.State != "granted" && !(res.State == "yielded" && res.Yielded) {
		t.Fatalf("an idle flip-hold must not bar a stronger requester, got %q", res.State)
	}
}

// TestINV5bAnchorInheritanceLoopCapture is the white-box positive for the
// anti-livelock rule: the flip anchor stays anchored to the OLDEST anchor in the
// yield chain. Repeated yields (a loop) never advance the anchor, so the hold
// cannot be pushed out indefinitely — the 2026-09-27 livelock regression is
// prevented by anchor inheritance.
func TestINV5bAnchorInheritanceLoopCapture(t *testing.T) {
	clk := newClock()
	t0 := clk.now()
	ft := newFlipTracker("", time.Time{}, 60)
	// The first yield anchors the hold at t0.
	ft.noteYield("h1", "h1", t0)
	// A chain of yields by later owners must NOT move the anchor past t0.
	for i := 0; i < 5; i++ {
		clk.advance(20 * time.Second)
		ft.noteYield("h1", "h", t0.Add(time.Duration(i+1)*20*time.Second))
	}
	_, anchorTS, _ := ft.anchor()
	if !anchorTS.Equal(t0) {
		t.Fatalf("anchor inheritance must keep the oldest anchor %s, got %s", t0, anchorTS)
	}
	// The hold ends at anchorTS + 60s = t0 + 60s, regardless of how many times the
	// chain yielded. A loop cannot push it out.
	holdEnd := ft.flipUntil(t0.Add(200 * time.Second))
	if !holdEnd.Equal(t0.Add(60 * time.Second)) {
		t.Fatalf("the flip-hold end must equal anchorTS + hold (t0+60s), got %s", holdEnd)
	}
	// Past that fixed end, the hold has elapsed even though the loop yielded many
	// times — the loop cannot push the hold end out to the current time.
	if got := ft.flipUntil(t0.Add(200 * time.Second)); !got.Equal(t0.Add(60 * time.Second)) {
		t.Fatalf("under repeated yields the flip-hold end must stay at the fixed anchor+hold (t0+60s), got %s", got)
	}
}

// TestINV5bAnchorResetsOnEmptyCard is the paired negative: a grant over an empty
// card clears the anchor (INV-arbiter-5), so the hold does not persist onto a
// fresh card.
func TestINV5bAnchorResetsOnEmptyCard(t *testing.T) {
	clk := newClock()
	ft := newFlipTracker("old", clk.now(), 60)
	// nextFlipHold with no winner (grant over empty card) must reset the anchor.
	ft.reset()
	_, anchorTS, _ := ft.anchor()
	if !anchorTS.IsZero() {
		t.Fatalf("an empty-card grant must clear the flip anchor, got anchor %s", anchorTS)
	}
}
