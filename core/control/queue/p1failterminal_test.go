package queue

// The 2026-12-10 17:15 incident: a P1 run's empty-body result terminalized as
// `result_invalid` (a transient ERROR) through Queue.Fail. Fail wrote the
// error row but never anchored the turn end, so the entry's P1 live mark —
// set at the accept (noteP1Activity, live=true) — survived the terminal. The
// cross-runtime hold (crossRuntimeHeld reads st.live) then held a due
// different-runtime P1 job on that entry for the full 1 h prune, even though
// the card had been idle since 17:15:22 (the operator's 17:15→17:19 wedge,
// cleared only by his mg3-control restart).
//
// The durable invariant: EVERY terminal write — done, cancelled AND error —
// ends the run's turn and clears the entry's P1 live mark (recordTurnEnd, the
// same critical-section seam CompleteWith/markCancel/cancelWithResult already
// use). This test fails on the old Fail (no anchor): the live mark would
// survive the error terminal.

import (
	"testing"
	"time"
)

// TestP1ErrorTerminalClearsTheLiveMark: a P1 job accepted onto an entry marks
// the entry's P1 live mark; terminalizing it as an ERROR (Queue.Fail — the
// incident's result_invalid path) must clear that mark so the entry no longer
// reads live to the cross-runtime hold.
func TestP1ErrorTerminalClearsTheLiveMark(t *testing.T) {
	t.Parallel()
	q, _, clk := capacityCanaryHarness(t)
	q.order.p1 = newP1Turns(true)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The P1 run the incident terminalized: admitted, accepted onto the entry.
	j := admitSess(t, q, "svc:fail", "model-coding", "ses-fail", 1)
	if _, err := q.markRunning(j, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	now := float64(clk.Now().Unix())

	// The accept marked the entry live: the cross-runtime hold reads it.
	if st := q.order.p1.entryState(entry, now); !st.live {
		t.Fatal("the entry must read live while the P1 run is generating")
	}

	// The incident's terminal: a transient error through Fail (result_invalid).
	if _, err := q.Fail(j, "result_invalid", "the run produced no retained result"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if got := status(t, q, j); got != StatusError {
		t.Fatalf("status = %v, want error", got)
	}

	// The terminal ended the run's turn: the live mark is gone. Pre-fix Fail
	// left the mark here (the stale P1 live mark that wedged the queue).
	if st := q.order.p1.entryState(entry, now); st.live {
		t.Fatal("the entry must not read live after an ERROR terminal (the stale P1 live mark)")
	}
}

// TestP1ErrorTerminalReleasesACrossRuntimeHold: the incident's consequence —
// after the P1 run terminalizes as an error, the entry is quiet past the
// reload-cost grace, so a due different-runtime P1 candidate is no longer held
// (cross_ready) and the flip proceeds.
func TestP1ErrorTerminalReleasesACrossRuntimeHold(t *testing.T) {
	t.Parallel()
	q, _, clk := capacityCanaryHarness(t)
	q.order.p1 = newP1Turns(true)
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	j := admitSess(t, q, "svc:fail", "model-coding", "ses-fail", 1)
	if _, err := q.markRunning(j, entry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.Fail(j, "result_invalid", "the run produced no retained result"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	// A little past the accept: the mark is cleared and the last activity is
	// the terminal, well inside any reload-cost grace.
	now := float64(clk.Now().Add(5 * time.Second).Unix())
	st := q.order.p1.entryState(entry, now)
	if st.live {
		t.Fatal("the entry must not read live after the error terminal")
	}
	// With no live mark and the last activity inside the grace, a due
	// different-runtime candidate is held ONLY by the reload-cost window, never
	// by a phantom live turn: once the window lapses it flips. (The live mark
	// would hold it FOREVER — the 1 h prune bound — the incident's wedge.)
	cross := p1Candidate{job: "cross", owner: "B", runtime: "model-1", queued: now}
	if got, why := chooseP1([]p1Candidate{cross}, p1Turn{}, st, "model-q", now, 300, 0, false); got != "cross" {
		t.Fatalf("due cross-runtime candidate after an error terminal = %q/%q, want cross (the phantom live mark is gone)", got, why)
	}
}
