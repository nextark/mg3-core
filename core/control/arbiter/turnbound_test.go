package arbiter

// THE TURN CLOCK IS UNEVADABLE (operator law: "a TURN is one queue job … it
// finishes the job and yields to same prio"). The external turn bound
// (renew.go extTurnBoundSecs) measures from the ROW's created_at — the
// FIRST-EVER take, which store.insert writes once and never re-stamps. This
// pin holds across the one adversarial sequence that could reset it: a
// release + re-acquire under the SAME job id (the re-grant mints no new
// created_at). It discriminates: if created_at were re-stamped at the
// re-grant, the final renewal's turn age would read 151s (< 300s) and the
// yield would never fire.
//
// Scenario shape (boundary_yield_test.go's conventions): an EXTERNAL
// (unit-less) holder — the personaA class — and the queue's durable wait claim
// as the equal-priority demand. The card resident must be disarmed before the
// re-acquire (the first grant armed it; a unit-less acquire over an armed
// resident is the flip family's stop-first path, not a row continuation).

import (
	"testing"
	"time"
)

func TestTurnBoundIsUnevadableAcrossReleaseReAcquire(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	ext := req("persona-a", 1, 1001)
	ext.Unit = "" // an EXTERNAL (unit-less) holder — the personaA class
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external acquire = %q, want granted", got.State)
	}
	// Keep the heartbeat fresh so the release below is a LIVE release (the row
	// survives as the flip-hold anchor instead of a dead-row reap).
	clk.advance(190 * time.Second) // t0+190
	if got := a.Renew(ext); got.State != "renewed" {
		t.Fatalf("heartbeat renew = %q, want renewed", got.State)
	}
	clk.advance(10 * time.Second) // t0+200
	if got := a.Release(ext); got.State != "released" {
		t.Fatalf("release = %q, want released", got.State)
	}
	// Residency released (the release-side restore actuated): the first grant
	// armed the card resident, and a unit-less re-acquire over an armed
	// resident is the flip family's stop-first path — with the resident
	// unloaded the re-acquire extends the same row, which is the sequence
	// this pin exists for.
	a.disarmResident(fixtureCard)
	// THE EVASION ATTEMPT: re-acquire the SAME job id. The row's first take
	// stays t0 (created_at is immutable); only start/expiry re-anchor.
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("re-acquire under the same job id = %q, want granted", got.State)
	}
	clk.advance(90 * time.Second) // t0+290
	c := queueClaim("async-v1-waiter")
	c.CreatedAt, c.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	// 290s from the FIRST take (90s of the re-granted lease): still inside
	// the turn — the same-job renewal is a heartbeat and must not yield.
	if got := a.Renew(ext); got.Yielded {
		t.Fatalf("a same-job renewal at 290s of the turn must be a heartbeat, got yielded: %+v", got)
	}
	// 351s from the FIRST take (151s of the re-granted lease): past the
	// 300s turn bound — the equal-priority waiter is yielded to despite the
	// release + re-acquire.
	clk.advance(61 * time.Second) // t0+351
	got := a.Renew(ext)
	if !got.Yielded || got.YieldReason != "turn_bound_exceeded" {
		t.Fatalf("same-job renewal at 351s of the FIRST take = %+v, want yielded/turn_bound_exceeded (the turn clock is unevadable)", got)
	}
}
