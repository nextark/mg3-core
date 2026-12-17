package queue

import (
	"testing"
	"time"
)

// The turn-end grace (operator law 2026-10-30): "pressing esc still needs to
// keep a grace just like a finished tool call would" — "15s or so maybe 30 to
// allow for subsequent message without losing the model". Ruling 2026-11-24:
// both legs are 7s (sameModelCanaryGrace 12->7, turnEndGrace 30->7). A turn
// END (a finished tool call OR an ESC/cancel) anchors two legs for turnEndGrace:
//
//  1. follow-up keep-ahead: the session's next queued message ranks ahead of
//     same-model peers (canaryRank with the turnEndGrace window, not the
//     in-loop canary window);
//  2. model hold: another runtime's band-1 coder turn cannot take the loaded
//     model away inside its 15s window anchored at the turn end
//     (runtimeStickyRank). Every other cross-runtime job waits for the loaded
//     runtime's queued work whatever the clock says (INV-queue-23).
//
// The ESC itself is the gateway's caller-gone cancel (admission.go) landing in
// markCancel — which records the turn end exactly like a tool-call completion
// (CompleteWith toolFollowup=true). Nothing stops the model; only the
// generation stops.
//
// Every fixture seeds the FOREIGN job first: the follow-up wins only through
// the grace (without it, FIFO picks the older foreign row).
func TestTurnEndGraceAfterCancel(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)

	// The session's ESC'd turn: queued then cancelled at t0 — the turn end.
	seedQueued(t, st, clk, "escaped", "rt-x", "ses-op", 1)
	now := float64(clk.Now().Unix())
	esc, ok, err := st.cas("escaped",
		`UPDATE jobs SET status='cancelled', finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "escaped")
	if err != nil || !ok {
		t.Fatalf("cancel seed: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(esc, now)

	// t0+5s (inside the 7s turnEndGrace): the foreign job is queued FIRST;
	// the session's follow-up must still win through the keep-ahead leg.
	clk.Advance(5 * time.Second)
	seedQueued(t, st, clk, "foreign", "rt-x", "ses-other", 1)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 1)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "followup" {
		t.Fatalf("at t0+5s pick = %v, want the session's follow-up (turnEndGrace keep-ahead)", got)
	}
}

func TestTurnEndGraceExpires(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)

	seedQueued(t, st, clk, "escaped", "rt-x", "ses-op", 1)
	now := float64(clk.Now().Unix())
	esc, ok, err := st.cas("escaped",
		`UPDATE jobs SET status='cancelled', finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "escaped")
	if err != nil || !ok {
		t.Fatalf("cancel seed: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(esc, now)

	// Past the window: the grace must not hold an idle session ahead of peers.
	// The foreign job is seeded strictly earlier (1s) so FIFO decides.
	clk.Advance(turnEndGrace + time.Second)
	seedQueued(t, st, clk, "foreign", "rt-x", "ses-other", 1)
	clk.Advance(time.Second)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 1)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "foreign" {
		t.Fatalf("at turnEndGrace+1s pick = %v, want the older foreign job (the grace lapsed)", got)
	}
}

// The model-hold leg: the turn end RE-ANCHORS the cross-model hold even when
// the original switch anchor has long lapsed — "without losing the model".
// Re-pinned 2026-11-11 (INV-queue-23): the switcher was a band-3 job held by
// the 30s window, which no longer exists (a band-3 switcher now waits with or
// without a turn end); the coder's 15s window is the clock a turn end anchors.
func TestTurnEndHoldsModelAgainstSwitcher(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)

	// t0: observe the runtime switch anchor (rt-x loaded) with a trivial pick,
	// then retire that warmup row so it never competes again.
	seedQueued(t, st, clk, "warmup", "rt-x", "ses-warm", 1)
	_ = o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil)
	warmAt := float64(clk.Now().Unix())
	if _, ok, err := st.cas("warmup",
		`UPDATE jobs SET status='done', finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		warmAt, warmAt, "warmup"); err != nil || !ok {
		t.Fatalf("retire warmup: ok=%v err=%v", ok, err)
	}

	// t0+35s: past crossModelP1Grace (15s) — the switch anchor has lapsed.
	// The turn ends here (ESC) and re-anchors the hold.
	clk.Advance(35 * time.Second)
	seedQueued(t, st, clk, "escaped", "rt-x", "ses-op", 1)
	now := float64(clk.Now().Unix())
	esc, ok, err := st.cas("escaped",
		`UPDATE jobs SET status='cancelled', finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "escaped")
	if err != nil || !ok {
		t.Fatalf("cancel seed: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(esc, now)

	// t0+45s (10s after the turn end): another runtime's band-1 coder turn is
	// queued FIRST, then the loaded runtime's own work. Without the turn-end
	// re-anchor the hold lapsed at t0+15 and FIFO would pick the switcher.
	clk.Advance(10 * time.Second)
	seedQueued(t, st, clk, "switcher", "rt-y", "ses-coder", 1)
	seedQueued(t, st, clk, "resident-work", "rt-x", "ses-other", 1)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "resident-work" {
		t.Fatalf("pick = %v, want the loaded runtime's work (the turn-end hold keeps the model)", got)
	}
}

// A finished tool call (CompleteWith toolFollowup=true) anchors the same grace
// as an ESC — the two are the operator's stated equivalence. Ruling 2026-11-24
// made both windows 7s (sameModelCanaryGrace and turnEndGrace), so this pin is
// the TERMINAL PATH (a done row with tool_followup=1 records the turn end), not
// a window-length distinction: at t0+5s the follow-up still ranks ahead, and
// at t0+8s the window has lapsed and the older foreign row goes.
func TestToolCallFinishAnchorsSameGrace(t *testing.T) {
	o, st, clk := ladderFixture(t, "rt-x", nil)

	seedQueued(t, st, clk, "toolturn", "rt-x", "ses-op", 1)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("toolturn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "toolturn")
	if err != nil || !ok {
		t.Fatalf("complete seed: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now) // what CompleteWith does for toolFollowup=true

	clk.Advance(5 * time.Second)
	seedQueued(t, st, clk, "foreign", "rt-x", "ses-other", 1)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 1)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "followup" {
		t.Fatalf("at t0+5s pick = %v, want the tool loop's follow-up (turnEndGrace)", got)
	}
	// The window lapsed (both legs are 7s now): the older foreign row goes.
	clk.Advance(turnEndGrace + time.Second)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "foreign" {
		t.Fatalf("past the window pick = %v, want the older foreign job (the grace lapsed)", got)
	}
}
