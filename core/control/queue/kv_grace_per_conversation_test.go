package queue

// The per-conversation KV-grace acceptance (operator directive: "make the kv
// grace (canary) treat each slot as its own device"; CORE_REQUESTS addendum
// "keep same-model session KV warm per engine slot").
//
// The gap this closes: the orderer recorded ONE grace anchor set per entry
// (canaryAt / turnEndAt / canarySession keyed by entry), so two conversations'
// grace shared one anchor set. A foreign turn-end while a window was live was
// DISCARDED (foreignToLiveCanary), and a later turn-end OVERWROTE the entry's
// anchors — so B's events refreshed, erased or stole A's deadline. TestKVGraceGapProbe
// proves the shared-anchor violation on the pre-fix state model; this file pins
// the per-conversation contract on the real queue: only a conversation's OWN
// accept/turn-end advances its window, and a peer's events never extend or
// erase it.
//
// The acceptance shape is the addendum's: alternate A and B through short gaps
// and a tool return; B never refreshes A's deadline; expiry alone triggers zero
// parks (a grace hold is a bounded defer — it issues no command; expiry only
// makes the idle slot eligible for displacement).

import (
	"testing"
	"time"
)

// TestPerConversationGraceIndependentAnchors: two conversations of one entry.
// A's turn end anchors A's window. B's turn end must anchor B's OWN window, not
// be discarded by A's live window and not overwrite A's. Each conversation's
// anchors advance only on its own activity.
func TestPerConversationGraceIndependentAnchors(t *testing.T) {
	t.Parallel()
	q, _, _ := gapHarness(t, defaultBandWaits)
	o := q.order
	const t0 = float64(1_730_000_000)

	jobA := Job{JobID: "jobA", Persona: "model-coding", SessionID: "ses-A", Priority: 1, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "GPU-A"}
	jobB := Job{JobID: "jobB", Persona: "model-coding", SessionID: "ses-B", Priority: 1, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "GPU-A"}

	// A's turn end anchors A's window at t0.
	o.recordTurnEnd(jobA, t0)
	// B's turn end at t0+1: A's window is live, but B is a DIFFERENT conversation
	// (its own device). Under the per-conversation model B anchors its OWN window;
	// it must not be discarded by A's live window, and it must not touch A's.
	o.recordTurnEnd(jobB, t0+1)

	o.rankMu.Lock()
	defer o.rankMu.Unlock()

	// A's deadline is still A's own: anchored at t0, untouched by B.
	if got := o.convTurnEndAt["GPU-A"]["ses-A"]; got != t0 {
		t.Fatalf("A's turn-end anchor = %v, want %v (A's window advances only on A's own activity)", got, t0)
	}
	// B anchored its own window at t0+1 — NOT discarded, NOT overwriting A.
	if got := o.convTurnEndAt["GPU-A"]["ses-B"]; got != t0+1 {
		t.Fatalf("B's turn-end anchor = %v, want %v (each conversation is its own device; a foreign turn-end anchors its own window, it is not discarded)", got, t0+1)
	}
	// A's window is still live on A's own clock (t0 + turnEndGrace), independent of B.
	if !o.convWindowLiveLocked("GPU-A", "ses-A", t0+6) {
		t.Fatalf("A's window must be live at t0+6 (within A's own 7s turn-end grace)")
	}
	if o.convWindowLiveLocked("GPU-A", "ses-A", t0+8) {
		t.Fatalf("A's window must have lapsed at t0+8 (past A's own 7s grace)")
	}
	// B's window is live on B's own clock (t0+1 + turnEndGrace), independent of A.
	if !o.convWindowLiveLocked("GPU-A", "ses-B", t0+7) {
		t.Fatalf("B's window must be live at t0+7 (within B's own 7s turn-end grace)")
	}
	if o.convWindowLiveLocked("GPU-A", "ses-B", t0+9) {
		t.Fatalf("B's window must have lapsed at t0+9 (past B's own 7s grace)")
	}
}

// TestPerConversationGraceBneverRefreshesA: the addendum's central acceptance.
// Alternate A and B through short gaps; every event of B must leave A's deadline
// exactly where it was. This is the "B never refreshes A's deadline" clause.
func TestPerConversationGraceBneverRefreshesA(t *testing.T) {
	t.Parallel()
	q, _, _ := gapHarness(t, defaultBandWaits)
	o := q.order
	const t0 = float64(1_730_000_000)

	mk := func(id, sess string, at float64) Job {
		return Job{JobID: id, Persona: "model-coding", SessionID: sess, Priority: 1, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "GPU-A"}
	}

	// A's turn end anchors A at t0.
	o.recordTurnEnd(mk("a1", "ses-A", t0), t0)

	// Record A's anchors.
	o.rankMu.Lock()
	aAt := o.convAcceptAt["GPU-A"]["ses-A"]
	aEnd := o.convTurnEndAt["GPU-A"]["ses-A"]
	o.rankMu.Unlock()

	// B's activity: accepts, turn ends, more accepts — none of it is A's.
	o.recordAccept(mk("b1", "ses-B", t0+1), "GPU-A", t0+1)
	o.recordTurnEnd(mk("b2", "ses-B", t0+2), t0+2)
	o.recordAccept(mk("b3", "ses-B", t0+3), "GPU-A", t0+3)
	o.recordTurnEnd(mk("b4", "ses-B", t0+4), t0+4)

	o.rankMu.Lock()
	defer o.rankMu.Unlock()
	// A's anchors are EXACTLY where B left them.
	if o.convAcceptAt["GPU-A"]["ses-A"] != aAt || o.convTurnEndAt["GPU-A"]["ses-A"] != aEnd {
		t.Fatalf("B's events moved A's anchors: accept %v->%v, turnEnd %v->%v (want unchanged)",
			aAt, o.convAcceptAt["GPU-A"]["ses-A"], aEnd, o.convTurnEndAt["GPU-A"]["ses-A"])
	}
	// And A's window is still on A's own clock, untouched.
	if !o.convWindowLiveLocked("GPU-A", "ses-A", t0+6) {
		t.Fatalf("A's window must still be live at t0+6 after B's activity (B cannot erase A's grace)")
	}
}

// TestPerConversationGraceExpiryTriggersNoPark: expiry alone makes the idle
// conversation's window lapse (the slot becomes eligible for displacement) but
// issues no command and parks no KV — a grace hold is a bounded defer, never a
// RAM action. With no waiter, advancing past A's grace simply stops holding A.
func TestPerConversationGraceExpiryTriggersNoPark(t *testing.T) {
	t.Parallel()
	q, _, _ := gapHarness(t, defaultBandWaits)
	o := q.order
	const t0 = float64(1_730_000_000)

	jobA := Job{JobID: "jobA", Persona: "model-coding", SessionID: "ses-A", Priority: 1, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "GPU-A"}
	o.recordTurnEnd(jobA, t0)

	// Inside the window: A's conversation is protected (its window live).
	if !o.convWindowLiveLocked("GPU-A", "ses-A", t0+3) {
		t.Fatalf("A's window must be live inside the grace")
	}
	// Past the window with no waiter: the window lapses on its own clock. Expiry
	// is the lapse of this predicate — there is no park, no save, no command; the
	// grace machinery never issues one. The slot is now eligible for displacement
	// under the ordinary rules (Model-B's parking policy applies only when another
	// eligible session actually needs the slot).
	if o.convWindowLiveLocked("GPU-A", "ses-A", t0+8) {
		t.Fatalf("A's window must lapse past the grace (expiry alone, no waiter)")
	}
}

// TestPerConversationGraceModelSwitchClearsStaleAffinity: a model switch must
// clear stale per-conversation affinity — the warm-KV evidence of a conversation
// does not survive the entry switching to a different runtime.
func TestPerConversationGraceModelSwitchClearsStaleAffinity(t *testing.T) {
	t.Parallel()
	q, _, _ := gapHarness(t, defaultBandWaits)
	o := q.order
	const t0 = float64(1_730_000_000)

	jobA := Job{JobID: "jobA", Persona: "model-coding", SessionID: "ses-A", Priority: 1, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "GPU-A"}
	o.recordTurnEnd(jobA, t0)
	if !o.convWindowLiveLocked("GPU-A", "ses-A", t0+3) {
		t.Fatalf("fixture: A's window must be live before the switch")
	}

	// The entry switches runtime: a REAL switch (changing away from a runtime it
	// was serving) re-times the entry. A conversation's stale warm-KV affinity
	// must not survive a switch it did not cause. (observeRank writes
	// runtimeSwitchedAt on a real switch; switchedAt is set on first observation
	// too and must NOT clear a live grace.)
	o.rankMu.Lock()
	o.runtimeSwitchedAt["GPU-A"] = t0 + 4 // a real switch AFTER A's turn end
	o.rankMu.Unlock()

	// After the switch, the stale per-conversation window is no longer honored:
	// a switch clears stale affinity (the addendum: "a model switch clears stale
	// affinity"). convWindowLiveLocked reads the entry's real-switch anchor: a
	// conversation whose anchors predate the switch has no live window.
	if o.convWindowLiveLocked("GPU-A", "ses-A", t0+5) {
		t.Fatalf("a stale per-conversation window must not survive a model switch (switch at t0+4, window checked at t0+5)")
	}
}

// TestPerConversationGraceOwnFollowupRanksAheadOnRankPath is the behavioral pin
// of the per-device wiring: a conversation whose OWN grace window is live ranks
// its follow-up ahead of an older peer, on the REAL rank path (selectBase ->
// preferredOver -> canaryRank -> canaryEntryLocked -> convWindowLiveLocked).
//
// This is the test that makes the per-conversation grace non-vacuous: it drives
// the production comparison chain with the ENTRY-level canary window lapsed, so
// ONLY the per-device leg can protect A's follow-up. Removing the per-conversation
// clause from canaryEntryLocked makes it fail (mutation-proven). The anchor-only
// tests above pin the state model; this one pins that the state CHANGES THE
// DISPATCH ORDER.
//
// The shape (the production concurrent case: a capacity-2 card, two sessions on
// two slots): B is running and holds the entry's PRIMARY canary window (live).
// A — the OTHER slot's conversation — turn-ends. A is foreign to B's live
// window, so the foreign guard stops A from stealing the entry canary; A's
// turn-end anchors ONLY A's own per-device window. A's follow-up — younger than
// an older foreign peer — must still rank ahead through A's OWN window, because
// the entry leg names B (not A) and B's window is a DIFFERENT device. This is
// the leg that makes "each slot its own device" real on the rank path: removing
// the per-conversation clause from canaryEntryLocked makes this test fail
// (mutation-proven) — with the clause gone, canaryEntryLocked(A) returns "" (A
// is not the entry canary) and the older peer wins.
func TestPerConversationGraceOwnFollowupRanksAheadOnRankPath(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixture(t, "rt-x", nil)
	const t0 = float64(1_730_000_000)

	// B is running and holds the entry's PRIMARY canary window: its accept at
	// t0-3 anchors canaryAt (live to t0-3+sameModelCanaryGrace = t0+4). B's
	// window is LIVE when A turn-ends, so A is foreign to it and cannot steal
	// the entry canary.
	bJob := Job{JobID: "b-job", Persona: "model-chat", NamedModel: "rt-x", SessionID: "ses-B",
		Priority: 2, Status: StatusRunning, ExecutedEntry: "entry-a"}
	o.recordAccept(bJob, "entry-a", t0-3)

	// A turn-ends at t0 on entry-a: A's OWN per-device window is live
	// (t0 .. t0+turnEndGrace). A is foreign to B's live window, so the foreign
	// guard stops A from becoming the entry canary — A's turn-end anchors ONLY
	// A's own per-device window (recordTurnEnd stamps it before the guard).
	aTurn := Job{JobID: "a-turn", Persona: "model-chat", NamedModel: "rt-x", SessionID: "ses-A",
		Priority: 2, Status: StatusDone, ToolFollowup: true, ExecutedEntry: "entry-a"}
	if err := st.insert(aTurn, t0); err != nil {
		t.Fatalf("insert a-turn: %v", err)
	}
	o.recordTurnEnd(aTurn, t0)

	// The entry canary is still B (A did not steal it), and B's window is live.
	o.rankMu.Lock()
	if o.canarySession["entry-a"] != "ses-B" {
		t.Fatalf("fixture: the entry canary must stay ses-B (A is foreign to B's live window), got %q", o.canarySession["entry-a"])
	}
	o.rankMu.Unlock()

	// t0+3s: inside A's own window (and inside B's entry window). A's follow-up
	// (younger) and an older foreign peer are queued. The entry leg names B, not
	// A, so ONLY A's OWN per-device window can protect A's follow-up.
	clk.Advance(3 * time.Second)
	seedQueued(t, st, clk, "peer", "rt-x", "ses-other", 2)   // older foreign peer
	seedQueued(t, st, clk, "a-followup", "rt-x", "ses-A", 2) // A's follow-up, younger
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "a-followup" {
		t.Fatalf("inside A's own window (entry canary is B) pick = %v, want A's follow-up (the per-device window protects A even though B holds the entry canary)", got)
	}

	// Past A's own window: A's device window lapsed. B's entry window (to t0+4)
	// is also past by t0+8, so NO grace protects A — the older peer goes (FIFO).
	clk.Advance(turnEndGrace + time.Second)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "peer" {
		t.Fatalf("past A's window pick = %v, want the older peer (no grace protects A once its device window lapsed)", got)
	}
}
