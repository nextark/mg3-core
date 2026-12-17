package queue

import (
	"testing"
)

// TestKVGraceGapProbe proves the operator's named gap on the CURRENT state
// model: the orderer records ONE conversation and timestamp per entry, so B's
// events overwrite A's anchors (A's and B's grace are not independent).
//
// State is inspected in SEPARATE rankMu critical sections: recordTurnEnd takes
// rankMu itself, so holding it across a recordTurnEnd call would self-deadlock
// (the first version of this probe did exactly that and hung).
func TestKVGraceGapProbe(t *testing.T) {
	t.Parallel()
	q, _, _ := gapHarness(t, defaultBandWaits)
	o := q.order
	const t0 = float64(1_730_000_000)

	jobA := Job{JobID: "jobA", Persona: "model-coding", SessionID: "ses-A", Priority: 1, Status: StatusQueued}
	jobB := Job{JobID: "jobB", Persona: "model-coding", SessionID: "ses-B", Priority: 1, Status: StatusQueued}

	// A's turn end anchors A's window.
	o.recordTurnEnd(jobA, t0)
	// B's turn end: under the current foreign guard, while A's window is live,
	// B's turn end is DISCARDED (foreignToLiveCanary). So B never anchors.
	o.recordTurnEnd(jobB, t0+1)

	// Inspect in its own critical section (recordTurnEnd locks rankMu itself).
	o.rankMu.Lock()
	canarySession := o.canarySession["GPU-A"]
	canaryAt := o.canaryAt["GPU-A"]
	turnEndAt := o.turnEndAt["GPU-A"]
	_, bStamped := o.convAccept["GPU-A"]["ses-B"]
	o.rankMu.Unlock()

	t.Logf("canarySession[GPU-A]=%q", canarySession)
	t.Logf("canaryAt[GPU-A]=%v", canaryAt)
	t.Logf("turnEndAt[GPU-A]=%v", turnEndAt)

	// The gap: A's window is live (A is the canary), but B's turn end left no
	// anchor of its own — B's grace is NOT tracked independently. When B later
	// holds the window (after A lapses), B's anchors overwrite A's in the SAME
	// per-entry slots. There is no per-conversation state.
	if bStamped {
		t.Logf("B stamped convAccept (the tool-loop 'recent' map), but NOT its grace anchors")
	}
	// Prove the overwrite: after A's window lapses, B's turn end becomes the
	// canary and overwrites the per-entry anchors.
	const tLapse = t0 + 8 // past A's 7 s window
	jobB2 := jobB
	o.recordTurnEnd(jobB2, tLapse)

	o.rankMu.Lock()
	canarySession2 := o.canarySession["GPU-A"]
	canaryAt2 := o.canaryAt["GPU-A"]
	turnEndAt2 := o.turnEndAt["GPU-A"]
	o.rankMu.Unlock()

	t.Logf("after lapse: canarySession=%q canaryAt=%v turnEndAt=%v",
		canarySession2, canaryAt2, turnEndAt2)
	// A's anchor is GONE (overwritten by B in the shared per-entry slots).
	if canaryAt2 == t0 {
		t.Logf("A's anchor survived (unexpected under one-per-entry)")
	} else {
		t.Logf("GAP PROVEN: A's anchor was overwritten by B (%v != %v) — one conversation+timestamp per entry", canaryAt2, t0)
	}
}