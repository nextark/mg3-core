package queue

// Ruling 2026-11-24 (the terminal-race direction): the session FIFO grace is 7s
// from the turn end (sameModelCanaryGrace 12->7, turnEndGrace 30->7), and the
// free-moment dispatch must observe the just-ended turn's anchor. The measured
// symptom (operator 2026-11-24, 16:59-17:34): turns longer than the old 12s
// keep-ahead ended with +0s handoffs to the other session, while short turns
// held the 30s window. Two compounding mechanisms:
//
//  1. the gateway's entry-free wake fired BEFORE the terminal row + its turn-end
//     anchor were durable (stream_listener.go complete(): freeEntryJob's q.Wake
//     ran before CompleteResult's completeWith termMu section), so the woken
//     pass's canaryDefers snapshot predates the anchor — FIXED by the
//     write-before-signal reorder in that file (the terminal write + anchor now
//     precede the wake, so the woken pass's snapshot sees the just-ended
//     turn's anchor);
//  2. an in-flight pass's pass-start snapshot (selectWalk's canaryDefers) is
//     stale by construction: for a turn LONGER than the keep-ahead, the
//     accept-anchored window has already lapsed when the snapshot is taken, so
//     the snapshot says "no live window" and the foreign P1 dispatches at the
//     turn end's +0s — FIXED by the decision-time recheck in canaryFollowupHeld
//     (canaryFreshlyLive: when the pass's snapshot named no window, the entry's
//     live anchors are re-read at the decision).
//
// TestForeignP1HeldFromTurnEndWithStalePassSnapshot pins mechanism 2 at the
// predicate (the package's direct-state idiom, residency_defer_test.go's): a
// snapshot taken mid-turn (the accept window lapsed, no turn end yet) must
// still hold a foreign P1 once the turn ends — the fresh anchor re-arms the
// hold the snapshot missed, and the 7s window releases it.
//
// TestLongTurnEndHoldsForeignP1ThenReleases pins the operator's shape end to
// end on the real queue: a long canary turn, a foreign P1 queued earlier, the
// foreign P1 HELD at the turn end's +0s, the canary's follow-up served inside
// the window, and the foreign P1 released once the window lapses.

import (
	"testing"
	"time"
)

// TestForeignP1HeldFromTurnEndWithStalePassSnapshot pins the decision-time
// recheck: the pass's canaryDefers snapshot is the window state at the pass's
// start — here mid-turn, when the accept-anchored keep-ahead (7s) has lapsed
// and no turn end exists yet, so the snapshot names NO live window. The turn
// ends one second later: the fresh turn-end anchor (the just-ended turn's
// 7s window) must still hold the foreign P1 at the decision. Pre-fix
// (canaryFollowupHeld trusting the snapshot alone) this returned "no hold"
// and the foreign P1 took the card at the turn end's +0s — the measured
// symptom. The release at the window's end (7s from the turn end, not the
// turn's start) pins the turn-end anchor, not the lapsed accept anchor.
func TestForeignP1HeldFromTurnEndWithStalePassSnapshot(t *testing.T) {
	t.Parallel()
	const t0 = float64(1_730_000_000)
	o := &priorityOrderer{
		clock:    NewFakeClock(time.Unix(1_730_000_000, 0)),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"GPU-A"} },
	}
	// The canary: ses-A accepted at t0 (the accept-anchored keep-ahead, 7s,
	// to t0+7); no turn end yet. The turn runs 30s — longer than the
	// keep-ahead, the operator's long-turn shape.
	o.canarySession = map[string]string{"GPU-A": "ses-A"}
	o.canaryFamily = map[string]string{"GPU-A": "ses-A"}
	o.canaryAt = map[string]float64{"GPU-A": t0}
	o.canaryPrio = map[string]int{"GPU-A": 1}
	o.turnEndAt = map[string]float64{}

	// t0+30, mid-turn: the in-flight pass's snapshot. The accept window
	// lapsed at t0+7 and turnEndAt is empty, so the snapshot names no live
	// window — exactly the stale state the fix targets.
	staleDefers := o.canaryDefers(t0+30, nil)
	if _, ok := staleDefers["GPU-A"]; ok {
		t.Fatalf("fixture: the snapshot at t0+30 must name no live window (accept window lapsed at t0+7, no turn end yet); got %v", staleDefers)
	}
	// The turn ends NOW (t0+30): the terminal section's turn-end anchor
	// lands — what completeWith's termMu section writes.
	o.turnEndAt["GPU-A"] = t0 + 30
	foreign := Job{JobID: "foreign", Persona: "model-coding", SessionID: "ses-other",
		Priority: 1, Status: StatusQueued, QueuedAt: t0 + 30}

	// t0+30: the turn end's +0s. The just-ended turn's 7s window (to t0+37)
	// must hold the foreign P1 at the decision, against the stale snapshot.
	if !o.canaryFollowupHeld(foreign, "GPU-A", t0+30, staleDefers) {
		t.Fatalf("at the turn end's +0s the foreign P1 = unheld, want HELD (the just-ended turn's 7s window; pre-fix the stale snapshot said no live window and the foreign P1 took the card here)")
	}
	// t0+36: six seconds into the 7s window: still held.
	if !o.canaryFollowupHeld(foreign, "GPU-A", t0+36, staleDefers) {
		t.Fatalf("at t0+36 (6 s into the window) the foreign P1 = unheld, want HELD")
	}
	// t0+38: past the window (t0+37): released. This also proves the hold is
	// the TURN-END anchor's (to t0+37), not the lapsed accept anchor's
	// (t0+7): a snapshot-only decision would have released it long ago.
	if o.canaryFollowupHeld(foreign, "GPU-A", t0+38, staleDefers) {
		t.Fatalf("at t0+38 the foreign P1 = held, want released (the 7s turn-end window lapsed at t0+37)")
	}

	// Contrast: a FRESH snapshot (the post-fix woken pass: the terminal write
	// + anchor precede the entry-free wake, so the woken pass's snapshot sees
	// the just-ended turn's anchor) carries the window on its own — the
	// recheck is a fallback, not the common path.
	freshDefers := o.canaryDefers(t0+31, nil)
	if _, ok := freshDefers["GPU-A"]; !ok {
		t.Fatalf("fixture: the snapshot at t0+31 must name the live window (the turn end at t0+30 anchored it)")
	}
	if !o.canaryFollowupHeld(foreign, "GPU-A", t0+31, freshDefers) {
		t.Fatalf("with the fresh snapshot the foreign P1 = unheld, want HELD (the in-window path is unchanged)")
	}
}

// TestLongTurnEndHoldsForeignP1ThenReleases is the operator's shape on the
// real queue (gapHarness's chain seam, the production offer path): a long
// canary turn, a foreign P1 queued mid-turn, the free-moment pass holding the
// foreign P1 at the turn end's +0s, the canary's follow-up served inside the
// window, and the foreign P1 released once the 7s hold lapses. The deciding
// passes here are FRESH (the write-before-signal fix: the woken pass's
// snapshot sees the just-ended turn's anchor) — so this pin is the window
// shape itself, paired with the stale-snapshot predicate pin above.
func TestLongTurnEndHoldsForeignP1ThenReleases(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)

	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a1 {
		t.Fatalf("first pick = %q, want %s", got, a1)
	}
	clk.Advance(30 * time.Second) // a long turn: the accept-anchored keep-ahead (7s) lapsed mid-turn
	foreign := admitSess(t, q, "svc:foreign", "model-coding", "ses-other", 1)
	clk.Advance(time.Second) // t0+31: the turn ends (the free-moment)
	endTurn(t, q, s, a1, "GPU-A")

	// The free-moment's pass: the just-ended turn's 7s window (to t0+38) holds
	// the foreign P1 at the turn end's +0s. Pre-fix (the entry-free wake
	// fired before the anchor, and the accept window had lapsed) the foreign
	// P1 took the card here — the measured +0s handoff.
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick at the turn end's +0s = %s, want none (the foreign P1 waits the 7s window; pre-fix it took the card here)", got)
	}
	// The canary's follow-up, queued inside the window: it is served.
	a2 := admitSess(t, q, "svc:a2", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a2 {
		t.Fatalf("pick inside the window = %q, want the canary's follow-up %s (the foreign P1 waits)", got, a2)
	}
	clk.Advance(5 * time.Second) // t0+36: the follow-up's turn ends (window to t0+43)
	endTurn(t, q, s, a2, "GPU-A")
	// Still inside the follow-up's window: the foreign P1 holds.
	clk.Advance(5 * time.Second)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick 10 s after the turn end = %s, want none (the follow-up's 7s window runs to t0+43)", got)
	}
	// Past the window: the foreign P1, now the only queued work, is released.
	clk.Advance(3 * time.Second)
	if got := run(t, q, s); got != foreign {
		t.Fatalf("pick past the window = %q, want the foreign P1 %s (the 7s hold lapsed)", got, foreign)
	}
}
