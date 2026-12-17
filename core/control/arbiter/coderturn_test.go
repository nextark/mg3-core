package arbiter

// The coder's grace is the coder's (coderturn.go). Live 2026-11-09: personaA's
// sessionless persona-i-vision tagger stream held the card-2 against personaA's P1
// scene-frame render, and the render's claims were answered with the unmapped
// `other`, so personaA stopped asking.

import (
	"testing"
	"time"
)

// TestSessionlessManagedStreamHandsTheCardToAnEqualExternal: a managed stream
// that is NOT a coder turn owes its card to an equal external claim at its job
// boundary — but per the operator's 2026-12-13 ruling the hand is owed the
// personaA grace: the boundary moment (the renewal naming no job) starts the
// card's grace clock (60 s on the card-1), and the hand fires only when it has
// run. Inside the grace the render's claim stands and the holder keeps the
// card; at grace+1 s the boundary renewal yields, and the render takes the
// card. Taking the grace out is making the first renewal yield.
func TestSessionlessManagedStreamHandsTheCardToAnEqualExternal(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })

	if got := a.Acquire(req("tagger", 1, 1000)); got.State != "granted" {
		t.Fatalf("tagger acquire = %q, want granted", got.State)
	}
	render := req("render", 1, 1001)
	render.Unit = ""
	got := a.Acquire(render)
	if got.State != refusalKindQueueBusy || got.RetryAfter <= 0 {
		t.Fatalf("render against a running job = %q retry=%v, want %q with a retry hint", got.State, got.RetryAfter, refusalKindQueueBusy)
	}
	// The job boundary: the renewal naming no job parks the holder and starts
	// the personaA grace's clock.
	park := req("tagger", 1, 1000)
	park.JobID = ""
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
	}
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
	if r := a.Renew(park); !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the tagger's boundary past the grace = %+v, want the same_priority_waiter yield", r)
	}
	if r := a.Release(req("tagger", 1, 1000)); r.State != "released" {
		t.Fatalf("tagger release = %q", r.State)
	}
	next := req("tagger", 1, 1000)
	next.JobID = "job-tagger-2"
	if r := a.Acquire(next); r.State == "granted" {
		t.Fatalf("the tagger's next job took the card back while the render waited")
	}
	// The handover: the render flips the card's resident out (the stop rides
	// the answer; the render's retry lands on the free card).
	if r := a.Acquire(render); r.State != "busy" || r.Grant == nil {
		t.Fatalf("render after the tagger's boundary = %q (%+v), want the flip (busy with the resident's stop)", r.State, r)
	}
}

func TestCoderTurnKeepsItsGraceAgainstAnEqualExternal(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })

	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("coder acquire = %q, want granted", got.State)
	}
	render := req("render", 1, 1001)
	render.Unit = ""
	if got := a.Acquire(render); got.State != refusalKindQueueBusy {
		t.Fatalf("render against the coder's turn = %q, want %q", got.State, refusalKindQueueBusy)
	}
	if r := a.Renew(req("coder", 1, 1000)); r.Yielded {
		t.Fatalf("the coder must keep its grace against an equal external, got %+v", r)
	}
	if r := a.Release(req("coder", 1, 1000)); r.State != "released" {
		t.Fatalf("coder release = %q", r.State)
	}
	next := req("coder", 1, 1000)
	next.JobID = "job-coder-2"
	if r := a.Acquire(next); r.State != "granted" {
		t.Fatalf("the coder's next turn = %q (%+v), want granted (coder wins the tie)", r.State, r)
	}
}
