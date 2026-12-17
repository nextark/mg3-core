package arbiter

import (
	"testing"
	"time"
)

// TestHandoffBarAppliesOnACardThatFlippedBefore pins PLAN.md F4 (incident
// 2026-11-04, O4): a weaker managed request is refused `higher_priority_waiter`
// on a free card while a stronger external claim waits, even though the card
// carries a flip tracker from an earlier flip. A strictly stronger request is
// still granted.
func TestHandoffBarAppliesOnACardThatFlippedBefore(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	// A P2 external claim waits behind a live managed holder, which then leaves.
	if res := a.Acquire(req("coder", 2, 1000)); res.State != "granted" {
		t.Fatalf("coder acquire = %q", res.State)
	}
	render := req("gpu-persona-a-render", 2, 1001)
	render.Unit = ""
	if res := a.Acquire(render); res.State == "granted" {
		t.Fatalf("the waiter took a live holder's card: %q", res.State)
	}
	if res := a.Release(req("coder", 2, 1000)); res.State != "released" {
		t.Fatalf("coder release = %q", res.State)
	}
	// The card flipped once in its life: a tracker with no flip in flight.
	a.flips[fixtureCard] = newFlipTracker("old-anchor", clk.now().Add(-time.Hour), 600)
	a.flips[fixtureCard].reset()

	clk.advance(5 * time.Second)
	if res := a.Acquire(req("persona-k", 4, 1002)); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P4 managed request on a free card with a P2 claim waiting = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	if res := a.Acquire(req("root", 1, 1002)); res.State != "granted" {
		t.Fatalf("a strictly stronger P1 request = %q, want granted", res.State)
	}
}

// TestHandoffBarYieldsToAFlipInFlight keeps the flip family's own rule: while
// a flip is pending for a requester, the bar does not second-guess its grant.
func TestHandoffBarYieldsToAFlipInFlight(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	flipper := req("flipper", 3, 1002)
	a.markPendingFlip(fixtureCard, flipper)
	if reason := a.handoffRefusal(flipper); reason != "" {
		t.Fatalf("a pending flip's own grant was barred: %q", reason)
	}
	_ = clk
}
