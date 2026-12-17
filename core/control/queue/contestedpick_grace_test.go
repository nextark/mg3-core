package queue

// PINS for the foreign-activity gate and the deterministic tiebreak (P0).
//
// These tests pin the FOREIGN-ACTIVITY destroyer class (lane-b D5): a foreign
// turn end or a foreign gap-pick must never steal or kill a LIVE canary
// window, and a same-second tie must be admission-seq FIFO (never a job-id
// coin flip). They are NOT the measured lost-follow-up row pair — that pair
// (28d33bc6 vs a58656b9) is reproduced state-for-state in
// lostfollowup_pair_test.go from the lane-b ground-truth rows; its mechanisms
// (the turn-START pick demotion, the terminal-anchor race, the FIFO deficit)
// live there.
//
// Determinism (P0 rework blocker 2): every admission carries an explicit uid
// (deriveJobID is then deterministic — no random suffix), and where a JOB-ID
// tiebreak would decide the pair, the uid pair is crafted so that tiebreak
// picks the WRONG row on EVERY run (uidPairWithIDOrder, premise asserted).
// The pre-fix job-id tiebreak was at ordering.go preferredOver's final term
// (pre-P0 line 501: `return a.JobID < b.JobID`).
//
// Every fixture seeds the foreign job FIRST (older admission) and in the SAME
// second as the follow-up: without the grace, FIFO/seq legitimately picks the
// older foreign row — the follow-up wins only through the grace.

import (
	"testing"
	"time"
)

// admitSess admits a queued job carrying a session id (the harness's
// admitQueued passes none; the canary machinery keys on SessionID).
func admitSess(t *testing.T, q *Queue, subject, persona, session string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: persona, Priority: &v, SessionID: session})
	if r.Error != nil {
		t.Fatalf("admit %s: %v", subject, r.Error)
	}
	return r.Job.JobID
}

// completeToolTurn completes a job exactly like CompleteWith(toolFollowup=true)
// — the finished-tool-call turn end on the real completion path.
func completeToolTurn(t *testing.T, q *Queue, id string) {
	t.Helper()
	if _, err := q.CompleteWith(id, map[string]any{"ok": true}, true, "model-coding"); err != nil {
		t.Fatalf("CompleteWith(%s): %v", id, err)
	}
}

// TestContestedPickFollowupBeatsOlderForeignAfterForeignTurnEnd pins the
// foreign-turn-end destroyer (lane-b D5): the ses-op tool turn ends at t0
// (tool_followup=1), a FOREIGN session's tool turn ends at t0+1 (its own
// tool_followup=1 completion), and at t0+3 — within the 12s floor, same
// second — the older foreign job and the ses-op continuation are queued
// together. The pick must be the continuation.
//
// Pre-rework the foreign turn end flipped the canary to ses-x and the pick
// fell through to the same-second job-id tiebreak (preferredOver's final
// term), which handed the slot to the older foreign row. The uid pair is
// crafted so that tiebreak picks the WRONG row on every run (reversed id
// order vs admission order — premise asserted in uidPairWithIDOrder).
func TestContestedPickFollowupBeatsOlderForeignAfterForeignTurnEnd(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// t0: the ses-op tool turn ends (tool_followup=1) — the grace opens.
	turn := admitSess(t, q, "svc:turn", "model-coding", "ses-op", 3)
	completeToolTurn(t, q, turn)

	// t0+1: a FOREIGN tool turn ends (its own tool_followup=1 completion).
	// Pre-rework this re-anchored the whole grace to ses-x (lane B-D5).
	clk.Advance(time.Second)
	xTurn := admitSess(t, q, "svc:x-turn", "model-coding", "ses-x", 3)
	completeToolTurn(t, q, xTurn)

	// t0+3 (same second; within the 12s floor): the OLDER foreign job first,
	// then the ses-op continuation. The uid pair is crafted so the pre-fix
	// job-id tiebreak (min id) picks aForeign — the WRONG row — on every run.
	clk.Advance(2 * time.Second)
	uidForeign, uidFollowup := uidPairWithIDOrder(t, true) // id(aForeign) < id(bFollowup)
	aForeign := admitSessUID(t, q, "svc:foreign", "model-coding", "ses-other", uidForeign, 3)
	bFollowup := admitSessUID(t, q, "svc:followup", "model-coding", "ses-op", uidFollowup, 3)

	clk.Advance(2 * time.Second) // the pick at t0+5, still inside both windows
	d, out := dispatchAccept(t, q)
	if out != OfferAccepted || d != bFollowup {
		t.Fatalf("contested pick = (%s,%v), want the within-grace continuation %s (a-foreign was %s; pin: preferredOver's tiebreak fell through to the pre-fix job-id flip after the foreign turn end stole the canary — recordTurnEnd must be canary-affine)",
			d, out, bFollowup, aForeign)
	}
}

// TestContestedPickFollowupBeatsOlderForeignAfterGapPick pins the gap-pick
// destroyer (lane-b D5 class): a foreign job picked in the 0-6s gap — before
// the continuation is even admitted — must NOT steal the live canary window.
// Pre-rework recordPick replaced canarySession on ANY pick, so the foreign
// session's older queued job then won the canaryRank comparison outright
// (the pre-fix decision is at the canary tier — deterministic regardless of
// ids; the crafted uids only keep any residual tiebreak regression visible
// too).
func TestContestedPickFollowupBeatsOlderForeignAfterGapPick(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// t0: the ses-op tool turn ends — the grace opens (30s turn-end window).
	turn := admitSess(t, q, "svc:turn", "model-coding", "ses-op", 3)
	completeToolTurn(t, q, turn)

	// t0+1: the gap — nothing of ses-op is queued yet. A foreign job of a
	// STRICTLY stronger band goes in the gap (since 2026-11-17 a no-better
	// one holds in the live window, canary_gap_hold_test.go). Its accept
	// must not steal the grace.
	clk.Advance(time.Second)
	gap := admitSess(t, q, "svc:gap", "model-coding", "ses-other", 2)
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != gap {
		t.Fatalf("gap pick = (%s,%v), want the gap job %s dispatched (the queue never holds an empty card)", id, out, gap)
	}

	// t0+3 (same second): the older foreign job (the gap session's backlog)
	// and the ses-op continuation.
	clk.Advance(2 * time.Second)
	uidForeign, uidFollowup := uidPairWithIDOrder(t, true)
	aForeign := admitSessUID(t, q, "svc:foreign", "model-coding", "ses-other", uidForeign, 3)
	bFollowup := admitSessUID(t, q, "svc:followup", "model-coding", "ses-op", uidFollowup, 3)

	clk.Advance(2 * time.Second)
	d, out := dispatchAccept(t, q)
	if out != OfferAccepted || d != bFollowup {
		t.Fatalf("contested pick = (%s,%v), want the within-grace continuation %s (a-foreign was %s; pin: the canaryRank comparison — a foreign gap pick must not replace a live canary, recordPick must be canary-affine)",
			d, out, bFollowup, aForeign)
	}
}

// TestGraceAnchorSurvivesFirstDispatchPass pins the wipe defect (lane-b D5
// class): a turn end recorded BEFORE the first dispatch pass must survive
// that pass. Pre-rework observeRank's lazy init re-created canarySession /
// canaryAt / turnEndAt as empty maps on the first pass and destroyed the live
// grace — the pair then tied at every tier and fell to the same-second
// tiebreak, which handed the slot to the older foreign row (the uid pair is
// crafted so that tiebreak picks the wrong row on every run). (The pre-rework
// turnend_grace_test.go cases were green only because the random job-id coin
// flip happened to sort "followup" before "foreign" — the wipe was masked.)
func TestGraceAnchorSurvivesFirstDispatchPass(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// t0: the ses-op tool turn ends BEFORE any dispatch pass has run (the
	// anchor exists; observeRank has not initialized its maps yet).
	turn := admitSess(t, q, "svc:turn", "model-coding", "ses-op", 3)
	completeToolTurn(t, q, turn)

	// Same second: the OLDER foreign job first, then the ses-op continuation.
	uidForeign, uidFollowup := uidPairWithIDOrder(t, true)
	aForeign := admitSessUID(t, q, "svc:foreign", "model-coding", "ses-other", uidForeign, 3)
	bFollowup := admitSessUID(t, q, "svc:followup", "model-coding", "ses-op", uidFollowup, 3)

	clk.Advance(2 * time.Second) // the first dispatch pass, inside the 30s window
	d, out := dispatchAccept(t, q)
	if out != OfferAccepted || d != bFollowup {
		t.Fatalf("first-pass pick = (%s,%v), want the within-grace continuation %s (a-foreign was %s; pin: observeRank's lazy init must not wipe canarySession/canaryAt/turnEndAt — the first pass used to destroy the recorded turn-end grace)",
			d, out, bFollowup, aForeign)
	}
}

// TestSameSecondTieIsAdmissionSeqFIFO (P0 0b): with no grace in play, a
// same-second pair must be ordered by ADMISSION SEQUENCE (seq FIFO) — never
// by the job id, which is a uid-derived hash (a coin flip as a tiebreak).
// The uid pair is crafted so the pre-fix job-id tiebreak picks the WRONG row
// (the later-admitted one, whose derived id sorts lower) on EVERY run.
func TestSameSecondTieIsAdmissionSeqFIFO(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	uidFirst, uidSecond := uidPairWithIDOrder(t, false) // id(second) < id(first)
	bFirst := admitSessUID(t, q, "svc:first", "model-coding", "ses-x", uidFirst, 3)
	aSecond := admitSessUID(t, q, "svc:second", "model-coding", "ses-y", uidSecond, 3)

	d, out := dispatchAccept(t, q)
	if out != OfferAccepted || d != bFirst {
		t.Fatalf("same-second pick = (%s,%v), want the first-admitted %s (second-admitted was %s; pin: preferredOver's tiebreak must be seq FIFO, never job id — the pre-fix job-id tiebreak picks the second-admitted row here on every run)",
			d, out, bFirst, aSecond)
	}
}

// TestForeignTurnEndDoesNotExtendCrossModelHold (0c, the sticky leg — lane
// B-D5): the cross-model hold is anchored at the runtime switch and extended
// ONLY by the canary's own activity. A FOREIGN turn end at t0+5 must not
// re-anchor it: the coder's window (15s) still lapses at t0+15 and another
// runtime's band-1 coder turn goes at t0+18. Pre-fix recordTurnEnd moved
// turnEndAt unconditionally, re-anchoring the hold to t0+5 and keeping the
// switcher out until t0+20. Re-pinned 2026-11-11 (INV-queue-23): this ran in
// band 3 against the 30s window, which no longer exists; the coder's 15s
// window is the one clock a turn end still anchors.
func TestForeignTurnEndDoesNotExtendCrossModelHold(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixture(t, "rt-x", nil)

	// t0: the runtime switch anchor (rt-x loaded) with a picked, accepted row
	// (CO-7: its accept makes ses-a the canary).
	seedQueued(t, st, clk, "anchor", "rt-x", "ses-a", 1)
	anchor := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil)
	if anchor == nil || anchor.JobID != "anchor" {
		t.Fatalf("anchor pick = %v, want anchor", anchor)
	}
	now := float64(clk.Now().Unix())
	o.recordAccept(*anchor, "", now)
	if _, ok, err := st.cas("anchor",
		`UPDATE jobs SET status='done', finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "anchor"); err != nil || !ok {
		t.Fatalf("retire anchor: ok=%v err=%v", ok, err)
	}

	// t0+5: a FOREIGN tool turn ends (ses-x != the canary ses-a, whose 12s
	// accept window is live). It must not move turnEndAt.
	clk.Advance(5 * time.Second)
	seedQueued(t, st, clk, "x-end", "rt-x", "ses-x", 1)
	now = float64(clk.Now().Unix())
	xEnd, ok, err := st.cas("x-end",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "x-end")
	if err != nil || !ok {
		t.Fatalf("complete x-end: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(xEnd, now) // what CompleteWith does at every done terminal

	// t0+18: past crossModelP1Grace (15s) from the switch anchor (t0) but
	// inside the window a foreign re-anchor would have opened (t0+5..t0+20).
	// The coder turn for the other runtime is queued FIRST; the hold lapsed
	// at t0+15 and FIFO must send it through.
	clk.Advance(13 * time.Second)
	seedQueued(t, st, clk, "switcher", "rt-y", "ses-z", 1)
	seedQueued(t, st, clk, "resident", "rt-x", "ses-y", 1)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "switcher" {
		t.Fatalf("at t0+18 pick = %v, want the other runtime's coder turn (a foreign turn end must NOT extend the hold past the original window)", got)
	}
}
