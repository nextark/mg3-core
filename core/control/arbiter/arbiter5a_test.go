package arbiter

// INV-arbiter-5: After a flip, the opposite flip is barred for the flip-hold
// window; the release-side restore is deferred. The hold unlocks only when (a)
// the holder is provably dead (INV-arbiter-8) or (b) resident-demand pressure is
// present. Idle residency does not enforce the hold; a re-grant over an
// un-restored card inherits the original flip anchor so a loop cannot out-wait
// the hold; a release whose holder is provably dead restores immediately,
// skipping the flip hold.
//
// The flip-hold is enforced by release.go's Release (deferred restore) and
// decision.go's applyFlipHoldUnlock (barrier / unlock). A real flip-over-yield is
// not reachable through the public Acquire surface (a reconstructed holder always
// opens a cooperative yield window first, so a stronger requester is told
// still_expiring before the flip rule runs). The flip-hold is nonetheless a
// persisted column the arbiter reads each cycle; this suite seeds a released
// holder's flip_hold_until to represent the post-flip anchor — the same
// persisted state a real flip produced — then drives the enforcement through the
// public Acquire/Release surface, asserting the barrier and its unlock triggers.

import (
	"testing"
	"time"
)

// seedReleasedFlipHolder persists an owner row on the fixture card with an open
// flip-hold (INV-arbiter-5), modeling a holder that has been released deferred and
// whose flip anchor still bars the card. The holder's identity is reconstructed
// live this cycle (PID + start-ticks present and verifiable) so it is the card's
// winner and the barrier path is taken.
func seedReleasedFlipHolder(t *testing.T, a *Arbiter, clk *fakeClock, owner string, prio int, holdFor time.Duration) {
	ownerPID := 1000
	if owner == "w" {
		ownerPID = 1002
	}
	holder := &holder{
		id:                owner,
		role:              "model-coding",
		priority:          prio,
		card:              fixtureCard,
		phase:             LeasePhaseActive,
		jobID:             "job-" + owner,
		start:             clk.now(),
		expiry:            clk.now().Add(900 * time.Second),
		lastHB:            clk.now(),
		claimedPID:        ownerPID,
		claimedStartTicks: 999,
		livePID:           ownerPID,
		liveStartTicks:    999,
		flipHoldUntil:     clk.now().Add(holdFor), // open flip-hold
		// The row this suite models IS released (the file comment above): a
		// deferred-restore anchor. Until 2026-11-04 the fixture left `released`
		// unset, so the suite pinned the unlock against a LIVE holder — the row
		// class the unlock must never touch (PLAN.md F1,
		// TestLiveHolderSurvivesFlipHoldUnlock).
		released: true,
	}
	if err := a.store.insert(holder, fixtureCard); err != nil {
		t.Fatalf("seed flip holder: %v", err)
	}
}

// TestINV5ReleaseIsDeferred is the positive: releasing a live holder defers the
// restore (INV-arbiter-5) and keeps the holder as the card's winner, so a fresh
// grant is barred.
func TestINV5ReleaseIsDeferred(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	// A real grant on an empty card has no flip anchor (flip_hold_until stays zero).
	a.Acquire(req("h", 2, 1000))
	if res := a.Release(req("h", 2, 1000)); res.State != "released" || res.Restore != "deferred" {
		t.Fatalf("live release must be released/deferred, got state=%q restore=%q", res.State, res.Restore)
	}
	// The released holder is a deferred-restore anchor, not a priority
	// competitor (F1): with no flip-hold it does not starve a more-urgent
	// request. (The anti-flap bar for a released row WITH an open flip-hold is
	// TestINV5HoldBarsHigherPriority.)
	if res := a.Acquire(req("w", 1, 1001)); res.State != "granted" {
		t.Fatalf("a released holder with no flip-hold must not bar a fresh grant, got %q", res.State)
	}
}

// TestINV5HoldBarsHigherPriority — SUPERSEDED by operator ruling 2026-10-30
// (the verified starvation: P1 renders sat in wait_claims behind flip-holds on
// physically free cards). The flip-hold may bar only the anti-flap case; it
// must NEVER bar a strictly-more-urgent waiter on an idle card ("no GPU idle
// while work is queued"). The old pin asserted the opposite (still_expiring).
func TestINV5HoldBarsHigherPriority(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second) // open hold
	res := a.Acquire(req("w", 1, 1002))
	if res.State == "still_expiring" || res.State == "refused" {
		t.Fatalf("a strictly-more-urgent waiter must NOT be barred by an open flip-hold on a free card, got %q", res.State)
	}
	if res.State != "granted" && !(res.State == "yielded" && res.Yielded) {
		t.Fatalf("the more-urgent waiter must take the card (granted or the cooperative yield), got %q", res.State)
	}
}

// TestINV5HoldElapsesUnlocks is the paired positive for unlock-by-time: once the
// window has elapsed the same waiter wins the card, and the holder is reaped
// (INV-arbiter-5).
func TestINV5HoldElapsesUnlocks(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)
	clk.advance(61 * time.Second) // hold window elapsed
	if res := a.Acquire(req("w", 1, 1002)); res.State != "granted" {
		t.Fatalf("after the flip-hold elapsed the waiter must win, got %q", res.State)
	}
	// The released holder was reaped and its row removed.
	if _, exists, _ := a.store.ownerState("h"); exists {
		t.Fatalf("the released holder must be reaped when the hold unlocks, row still present")
	}
}

// TestINV5IdleResidencyKeepsHold is the paired negative: after a deferred release
// with no resident-demand pressure and the hold still open, idle residency does
// not force-stop the holder — its row persists (deferred restore) and the flip
// anchor is preserved with the hold still in the future (INV-arbiter-5). The
// hold's barrier and its demand-pressure unlock are the paired positives in
// arbiter5a and arbiter5b.
func TestINV5IdleResidencyKeepsHold(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second) // open hold, no demand
	// Deferred release: the live holder is NOT reaped; its row persists.
	if res := a.Release(req("h", 2, 1000)); res.State != "released" || res.Restore != "deferred" {
		t.Fatalf("live release must be released/deferred, got state=%q restore=%q", res.State, res.Restore)
	}
	row, exists, err := a.store.ownerState("h")
	if err != nil || !exists {
		t.Fatalf("deferred holder row must persist, exists=%v err=%v", exists, err)
	}
	// The flip-hold anchor is preserved and still in the future — idle residency
	// did not clear it or unlock the hold.
	if !row.flipHoldUntil.After(clk.now()) {
		t.Fatalf("the flip-hold must remain open after an idle deferred release, flipHoldUntil=%s now=%s", row.flipHoldUntil, clk.now())
	}
}

// TestINV5DeadReleaseImmediate is the paired positive for unlock-by-death: a
// release whose holder is provably dead restores immediately (INV-arbiter-5/8),
// skipping the flip hold and clearing the anchor.
func TestINV5DeadReleaseImmediate(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	a.Acquire(req("h", 2, 1000))
	liv.markGone(1000) // holder provably dead
	if res := a.Release(req("h", 2, 1000)); res.State != "released" || res.Restore != "immediate" {
		t.Fatalf("dead release must be released/immediate, got state=%q restore=%q", res.State, res.Restore)
	}
	// A fresh owner admits — the dead slot is free.
	if res := a.Acquire(req("w", 2, 1001)); res.State != "granted" {
		t.Fatalf("a fresh owner must admit after a dead-holder release, got %q", res.State)
	}
}

// TestINV5DeadHolderReleasedBarsNoLonger is the paired negative for the dead
// path: after a dead holder is released immediately, no flip-hold remains, so the
// barrier never re-applies.
func TestINV5DeadHolderReleasedNoBar(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	a.Acquire(req("h", 2, 1000))
	liv.markGone(1000)
	a.Release(req("h", 2, 1000))
	// The anchor is cleared; a subsequent grant is not barred.
	row, _, _ := a.store.ownerState("h")
	_ = row
	// OwnerState("h") no longer exists (reaped on the dead release).
	if _, exists, _ := a.store.ownerState("h"); exists {
		t.Fatalf("dead holder row must be removed on immediate release")
	}
}
