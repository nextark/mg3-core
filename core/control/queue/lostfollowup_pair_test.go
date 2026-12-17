package queue

// THE measured lost-follow-up row pair — reproduced state for state.
//
// Ground truth: lane-b-queue-grace.md "LIVE PICK FORENSICS 2026-11-01 13:5x"
// (the sole authority for this pair). Quoted rows (whole-second floors):
//
//	"67ad4f94 q=062.0 s=062.0 f=083.0 tool_followup=1"
//	"28d33bc6 q=062.0 s=083.0 f=094.0 tf=1"
//	"a58656b9 q=083.0 s=094.0 f=129.0 tf=1"
//
// — all persona card-a-q6, priority=1, single-entry chain, two sessions (big
// ses_e6cfd9ff… / small ses_e8ccecc…). Contested pick #1 (the deciding pass
// T2≈083.5x, now=1793537083.0) was lost at tier 6 QueuedAt (062.0 < 083.0)
// because the canary window was DEAD at tier 4, via three compounding
// mechanisms:
//
//	1. the canary's OWN turn-START pick at 062 rewrote canaryAt while
//	   turnEndAt held 061.x — the turnEndAt==canaryAt equality broke and
//	   demoted the live 30s follow-up window to a 12s window from the stale
//	   pick anchor ("lapsed at 074.0, before the follow-up even existed
//	   (queued 083.0, i.e. INSIDE the turn)");
//	2. the fresh recordTurnEnd of 67ad4f94 at 083.45 raced the pump ("in
//	   CompleteWith the cas runs pruneTerminalRetention … BEFORE
//	   recordTurnEnd … the pump's event/250ms pass can pick in between");
//	3. the FIFO deficit: with the window dead the decision falls to tier 6
//	   QueuedAt where the older foreign row (q=062.0) always beats the
//	   continuation (q=083.0).
//
// ("The job-id coin-flip (ordering.go:501 …) never fired — it is a latent
// nondeterminism for ties between non-canary rows, not the cause here.")
//
// Test-to-timeline mapping (each test names the lane-b rows it reproduces):
//
//   - TestLostFollowupPairMeasuredTimeline — the whole timeline: the 061
//     previous turn end, contested pick #2 at 062.0 ("67ad4f94 won via tier
//     4"), the 062 turn-START pick (the demoting own pick), the 083.0
//     follow-up queued inside the turn, and contested pick #1 observed at
//     the entry-free signal (the measured T2 / prune-before-recordTurnEnd
//     gap). Must fail on the pre-rework code, pass after it.
//   - TestTurnStartPickKeepsFollowupWindow — mechanism 1 alone: the 062
//     pick must never disarm the 061.x follow-up window; the pair is
//     contested BEFORE any terminal (the pre-anchor observation standing
//     alone).
//   - TestTurnEndAnchorVisibleAtEntryFreeSignal — mechanism 2 alone: with NO
//     previous window to fall back on, the fresh turn-end anchor must be
//     visible at the entry-free wake (the pump's deciding pass), i.e.
//     recorded atomically with/before the terminal write (+ its prune).
//   - TestCanaryFollowupDefer* — mechanism 3 (lane-b F4 bounded defer) and
//     its release clauses.
//
// Determinism (P0 rework blocker 2): every admission here carries an
// explicit uid, so deriveJobID is deterministic (no random suffix). Where a
// JOB-ID tiebreak would decide, the uid pair is crafted so that tiebreak
// picks the WRONG row on every run (uidPairWithIDOrder).

import (
	"fmt"
	"testing"
	"time"
)

// uidPairWithIDOrder returns two uids whose DERIVED job ids order with
// (firstIDLower) or against (false) their admission order (uid1 is admitted
// first). deriveJobID is deterministic for a uid (sha256 of the uid alone
// for a non-family persona), so the pair discriminates a job-id tiebreak on
// EVERY run: a job-id tiebreak follows the id order, seq FIFO follows
// admission order. A uid-less admission mints a RANDOM id suffix, so a
// tiebreak regression test built on uid-less rows is itself a coin flip —
// the premise is asserted here so a derivation change fails loudly instead
// of silently removing the discrimination.
func uidPairWithIDOrder(t *testing.T, firstIDLower bool) (uid1, uid2 string) {
	t.Helper()
	for i := 0; i < 1<<16; i++ {
		u1 := fmt.Sprintf("p0-uid-a-%d", i)
		u2 := fmt.Sprintf("p0-uid-b-%d", i)
		id1, err1 := deriveJobID(u1, "model-coding")
		id2, err2 := deriveJobID(u2, "model-coding")
		if err1 != nil || err2 != nil {
			t.Fatalf("deriveJobID: %v / %v", err1, err2)
		}
		if id1 == id2 {
			continue
		}
		if (id1 < id2) == firstIDLower {
			return u1, u2
		}
	}
	t.Fatalf("no uid pair with derived-id order firstIDLower=%v in the search space", firstIDLower)
	return "", ""
}

// admitSessUID admits a queued job with a session id AND an explicit uid (a
// deterministic derived job id). A uid'd admit starts prepared (INV-queue-2)
// and is released here; the release preserves queued_ts, so same-second
// admissions keep equal QueuedAt and distinct seq.
func admitSessUID(t *testing.T, q *Queue, subject, persona, session, uid string, prio int) string {
	t.Helper()
	v := prio
	r := q.Admit(AdmitInput{Subject: subject, Persona: persona, Priority: &v, SessionID: session, UID: uid})
	if r.Error != nil {
		t.Fatalf("admit %s (uid=%s): %v", subject, uid, r.Error)
	}
	if res := q.ReleasePrepared(r.Job.JobID); res.Err != nil {
		t.Fatalf("ReleasePrepared(%s): %v", r.Job.JobID, res.Err)
	}
	return r.Job.JobID
}

// TestLostFollowupPairMeasuredTimeline reproduces the measured pair end to
// end (see the file header for the quoted lane-b rows). The deciding pass is
// observed at the pump's actual wake point — the entry-free signal
// (notifyTerminal) — which pre-rework fired between the done row (and its
// pruneTerminalRetention) and recordTurnEnd: exactly the measured
// "the pump's event/250ms pass can pick in between" gap.
func TestLostFollowupPairMeasuredTimeline(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	st := newTempStore(t, "measuredpair")
	clk := NewFakeClock(time.Unix(1_793_537_000, 0)) // lane-b base: T2 now=1793537083.0

	const sesBig, sesSmall = "ses_e6cfd9ff-big", "ses_e8ccecc-small"
	var bigTurn, bigFollowup, t2Pick string
	var q *Queue
	q = newFromStore(reg, st, Options{Clock: clk,
		OnTerminal: func(jobID string) {
			if jobID != bigTurn {
				return // the 061 previous-turn terminal is not the measured T2
			}
			// T2 ≈ 083.5x: the pump wakes at the entry-free signal and runs
			// its deciding pass "with both jobs unheld".
			d, out, err := q.Dispatch(&countingSeam{accept: true})
			if err != nil || out != OfferAccepted {
				t.Errorf("T2 dispatch: out=%v err=%v", out, err)
				return
			}
			t2Pick = d.JobID
		}})
	t.Cleanup(func() { _ = q.Close() })

	// t=061.x: the big session's PREVIOUS turn ends ("turnEndAt held the
	// previous turn-end (061.x)").
	clk.Advance(61 * time.Second)
	prevTurn := admitSessUID(t, q, "svc:prev", "model-coding", sesBig, "lp-prev", 1)
	completeToolTurn(t, q, prevTurn) // tool_followup=1 -> recordTurnEnd at 061

	// t=062.0: contested pick #2 — the same-second tie ("Contested pick #2
	// (062.0 same-second tie): 67ad4f94 won via tier 4"). 28d33bc6 (small)
	// and 67ad4f94 (big turn) queue in the same second.
	clk.Advance(time.Second)
	smallJob := admitSessUID(t, q, "svc:small", "model-coding", sesSmall, "lp-small", 1) // 28d33bc6
	bigTurn = admitSessUID(t, q, "svc:bigturn", "model-coding", sesBig, "lp-bigturn", 1) // 67ad4f94
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != bigTurn {
		t.Fatalf("contested pick #2 = (%s,%v), want %s (lane-b: 67ad4f94 won via tier 4 — the 061.x window was live)", id, out, bigTurn)
	}
	// The pick above IS the measured turn-START pick at 062 — the mechanism-1
	// destroyer ("the 062 recordPick overwrote canaryAt to 062.0 while
	// turnEndAt held the previous turn-end (061.x)"). Its accept starts the
	// 20.4s turn (s=062.0).

	// t=083.0: the big follow-up queues INSIDE the turn ("queued 083.0, i.e.
	// INSIDE the turn").
	clk.Advance(21 * time.Second)
	bigFollowup = admitSessUID(t, q, "svc:followup", "model-coding", sesBig, "lp-followup", 1) // a58656b9

	// t=083.45 (floor 083.0): the predecessor's turn completes
	// (f=083.0, tool_followup=1). The pump's deciding pass runs at the
	// entry-free signal — captured in the OnTerminal hook above.
	completeToolTurn(t, q, bigTurn)

	if t2Pick != bigFollowup {
		t.Fatalf("contested pick #1 (T2, now=1793537083.0) = %s, want %s (a58656b9); pre-rework the pick fell through tier 4 (dead window) to tier 6 QueuedAt and %s (28d33bc6, q=062.0) won — the measured loss",
			t2Pick, bigFollowup, smallJob)
	}
	_ = smallJob
}

// TestTurnStartPickKeepsFollowupWindow pins mechanism 1 alone (lane-b F2):
// an OWN pick must never shorten or disarm a pending turn-end follow-up
// window. The timeline is the measured one up to T2 with the predecessor
// STILL RUNNING — the pre-anchor observation standing alone: the follow-up
// queues INSIDE the turn (inside the 061.x window, which the 062 turn-START
// pick must not demote to its own shorter keep-ahead). Ruling 2026-11-24
// made both windows 7s, so the 062 pick's keep-ahead (to t0+69) now BEATS the
// 061 turn-end window (to t0+68) — the follow-up at t0+66.5 is covered by the
// max of both anchors, exactly the "never demoted" property.
func TestTurnStartPickKeepsFollowupWindow(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	st := newTempStore(t, "demotedwindow")
	clk := NewFakeClock(time.Unix(1_793_537_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })

	const sesBig, sesSmall = "ses_e6cfd9ff-big", "ses_e8ccecc-small"

	clk.Advance(61 * time.Second) // t=061.x: the previous turn ends
	prevTurn := admitSessUID(t, q, "svc:prev", "model-coding", sesBig, "dm-prev", 1)
	completeToolTurn(t, q, prevTurn)

	clk.Advance(time.Second) // t=062.0: the same-second pair + the turn-START pick
	smallJob := admitSessUID(t, q, "svc:small", "model-coding", sesSmall, "dm-small", 1)
	bigTurn := admitSessUID(t, q, "svc:bigturn", "model-coding", sesBig, "dm-bigturn", 1)
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != bigTurn {
		t.Fatalf("turn-START pick = (%s,%v), want %s (the 061.x window)", id, out, bigTurn)
	}

	clk.Advance(4 * time.Second) // t=066: the follow-up queues INSIDE the turn
	bigFollowup := admitSessUID(t, q, "svc:followup", "model-coding", sesBig, "dm-followup", 1)

	// t=066.5 (floor 066.0): the contested pair, predecessor still running —
	// inside the 062 turn-START pick's keep-ahead (to 069) and the 061
	// turn-end window (to 068): the max of both anchors covers it.
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != bigFollowup {
		t.Fatalf("contested pick = (%s,%v), want %s (the 061.x window must survive the 062 turn-START pick: max of both anchors, never demoted — lane-b F2); pre-fix the demoted 12s window lapsed at 074.0 and %s won at tier 6 QueuedAt",
			id, out, bigFollowup, smallJob)
	}
	_ = smallJob
}

// TestCanaryRankFollowupWindowSurvivesTurnStartPick pins the mechanism-1
// SINGLE-OWNER property (the durable contract behind the measured destroyer)
// at the rank level, DEFER-FREE and tiebreak-free. The pick-path pins run
// through selectNext, where the F4 defer's canaryLiveLocked could mask a
// canaryRank window drift, and the turnend/inv5 fixtures keep
// turnEndAt==canaryAt where the old and new window logic agree. Here the
// demotion scenario is EXACT — turnEndAt ≠ canaryAt (a turn-start pick after
// a turn end) — and the follow-up window (max of both anchors, never demoted)
// must still rank the follow-up through canaryRank alone (lane-b F2). Ruling
// 2026-11-24 made both legs 7s: with the accept the LATER anchor (the
// measured 061/062 shape), max(canaryAt+7s, turnEndAt+7s) equals the pick
// anchor's window, so the old equality demotion is value-neutral here — the
// pin now guards that the split-anchor state keeps the window live from the
// pick anchor (a follow-up queued inside the turn is covered) and that the
// idle canary lapses at the window's end.
func TestCanaryRankFollowupWindowSurvivesTurnStartPick(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixture(t, "rt-x", nil)

	// t0: the ses-op tool turn ends (the 061.x-style anchor:
	// turnEndAt == canaryAt == t0).
	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 3)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)

	// t0+1: the turn START — the session's next turn job is picked and
	// accepted, and recordAccept rewrites canaryAt to t0+1 while turnEndAt
	// holds t0 (CO-7: the accept is the canary's activity, not the pick).
	clk.Advance(time.Second)
	seedQueued(t, st, clk, "next-turn", "rt-x", "ses-op", 3)
	got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil)
	if got == nil || got.JobID != "next-turn" {
		t.Fatalf("turn-START pick = %v, want next-turn", got)
	}
	o.recordAccept(*got, "", float64(clk.Now().Unix()))

	// The demotion precondition: the two anchors are split — exactly the
	// state in which the old equality demotion killed the window.
	o.rankMu.Lock()
	at, te := o.canaryAt["entry-a"], o.turnEndAt["entry-a"]
	o.rankMu.Unlock()
	if at == te {
		t.Fatalf("fixture: turnEndAt==canaryAt (%v) — the demotion scenario needs them split", at)
	}

	// t0+4: the follow-up queues INSIDE the long turn (the window from the
	// pick anchor runs to t0+8). canaryRank alone must rank it — no
	// selectNext pass, no F4 defer, no tiebreak involved.
	clk.Advance(3 * time.Second)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 3)
	rows := mustRows(t, st)
	var followup *Job
	for i := range rows {
		if rows[i].JobID == "followup" {
			followup = &rows[i]
		}
	}
	if followup == nil {
		t.Fatal("followup row missing")
	}
	if r := o.canaryRank(*followup, float64(clk.Now().Unix())); r != 0 {
		t.Fatalf("canaryRank(followup) at t0+4 = %d, want 0 — the follow-up window is max(canaryAt+7s, turnEndAt+7s), never demoted by the turn-start pick (lane-b F2); pre-ruling its 12s window lapsed at t0+13", r)
	}
	// Contrast: past the +7s follow-up window (from the pick anchor, to t0+8)
	// the rank is neutral again — an idle canary never holds the card.
	clk.Advance(4 * time.Second)
	if r := o.canaryRank(*followup, float64(clk.Now().Unix())); r != 1 {
		t.Fatalf("canaryRank(followup) past the window = %d, want 1 (the follow-up window lapses)", r)
	}
}

// TestTurnEndAnchorVisibleAtEntryFreeSignal pins mechanism 2 alone (lane-b's
// race): the turn-end anchor must be recorded atomically with/before the
// terminal write (+ its prune) so the pump's deciding pass — which wakes on
// the entry-free signal — can never observe the window missing. There is NO
// previous window to fall back on here: only the fresh anchor of THIS turn's
// completion covers the follow-up.
func TestTurnEndAnchorVisibleAtEntryFreeSignal(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	st := newTempStore(t, "anchorrace")
	clk := NewFakeClock(time.Unix(1_793_537_000, 0))

	const sesBig, sesSmall = "ses_e6cfd9ff-big", "ses_e8ccecc-small"
	var bigTurn, bigFollowup, t2Pick string
	var q *Queue
	q = newFromStore(reg, st, Options{Clock: clk,
		OnTerminal: func(jobID string) {
			if jobID != bigTurn {
				return
			}
			d, out, err := q.Dispatch(&countingSeam{accept: true})
			if err != nil || out != OfferAccepted {
				t.Errorf("entry-free dispatch: out=%v err=%v", out, err)
				return
			}
			t2Pick = d.JobID
		}})
	t.Cleanup(func() { _ = q.Close() })

	// t=000: the big session's FIRST turn starts (no prior turn end exists).
	bigTurn = admitSessUID(t, q, "svc:bigturn", "model-coding", sesBig, "ar-bigturn", 1) // first: seq FIFO
	smallJob := admitSessUID(t, q, "svc:small", "model-coding", sesSmall, "ar-small", 1)
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != bigTurn {
		t.Fatalf("turn-START pick = (%s,%v), want %s (seq FIFO — first admitted)", id, out, bigTurn)
	}

	// t=021: the follow-up queues INSIDE the turn.
	clk.Advance(21 * time.Second)
	bigFollowup = admitSessUID(t, q, "svc:followup", "model-coding", sesBig, "ar-followup", 1)

	// t=021 (floor): the turn completes (tool_followup=1); the deciding pass
	// runs at the entry-free signal — the measured race point.
	completeToolTurn(t, q, bigTurn)

	if t2Pick != bigFollowup {
		t.Fatalf("entry-free pick = %s, want %s (the fresh turn-end anchor must be visible at the wake — recorded atomically with the terminal write + its prune); pre-fix the anchor landed after the pump's pass and %s won at tier 6 QueuedAt",
			t2Pick, bigFollowup, smallJob)
	}
	_ = smallJob
}

// TestCanaryFollowupDeferDefersNoBetterForeign pins mechanism 3 (lane-b F4
// "tiebreak-only → bounded defer"): when both jobs are queued at the same
// boundary, the tier-4 tiebreak alone cannot cluster — here the foreign job
// even wins the KV tier BELOW the canary tier. While the live canary session
// has queued work inside its follow-up window, a foreign job of no-better
// aged priority defers (policy hold canary_followup_deferred) so the queued
// continuation is served first.
func TestCanaryFollowupDeferDefersNoBetterForeign(t *testing.T) {
	t.Parallel()
	kv := func(j Job, _ string) int {
		if j.JobID == "foreign" {
			return 0 // warm — wins tier 3 (below the canary tier) outright
		}
		return 2 // cold
	}
	o, st, clk := ladderFixture(t, "rt-x", kv)

	// t0: the ses-op tool turn ends — the follow-up window opens.
	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 2)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)

	// t0+1: the continuation and the foreign job queue at the same boundary.
	clk.Advance(time.Second)
	seedQueued(t, st, clk, "foreign", "rt-x", "ses-other", 2)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 2)

	if got := o.selectNext(nil); got == nil || got.JobID != "followup" {
		want := "followup"
		if got == nil {
			t.Fatalf("pick = nil, want %s (F4: the no-better foreign job defers behind the live canary's queued continuation)", want)
		}
		t.Fatalf("pick = %s, want %s (F4: the foreign job's warm KV tier must not beat the live canary's queued continuation at the same boundary; pre-F4 it won at tier 3)",
			got.JobID, want)
	}
}

// TestCanaryFollowupDeferReleasesStrongerAged pins F4's pure-priority clause:
// a STRICTLY stronger aged priority releases immediately (INV-queue-4/5 —
// the defer must never reorder across the aged-priority tier).
func TestCanaryFollowupDeferReleasesStrongerAged(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixture(t, "rt-x", nil)

	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 3)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)

	clk.Advance(time.Second)
	seedQueued(t, st, clk, "foreign", "rt-x", "ses-other", 1) // P1: strictly stronger
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 3)

	if got := o.selectNext(nil); got == nil || got.JobID != "foreign" {
		gotID := "<nil>"
		if got != nil {
			gotID = got.JobID
		}
		t.Fatalf("pick = %s, want foreign (F4 must release a strictly stronger aged priority immediately — pure priority is preserved)", gotID)
	}
}

// TestCanaryFollowupDeferReleasesPastBound pins F4's starvation clause
// (INV-queue-6/7: policy holds yield to the bound): a past-bound foreign job
// dispatches despite the live window. The pair is P1/P1 so the aged rule
// alone cannot release it (P1 never ages: equal aged priority) — only the
// starvation clause can.
func TestCanaryFollowupDeferReleasesPastBound(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)

	// The foreign P1 has waited past the bound (its aged priority stays 1 —
	// P1 never ages — so F4's aged rule alone would defer it).
	foreign := admitSess(t, q, "svc:foreign", "model-coding", "ses-other", 1)
	clk.Advance(time.Duration(defaultBandWaits[0]) * time.Second) // W(1): due

	turn := admitSess(t, q, "svc:turn", "model-coding", "ses-op", 1)
	completeToolTurn(t, q, turn) // tool_followup=1 -> the follow-up window opens
	followup := admitSess(t, q, "svc:followup", "model-coding", "ses-op", 1)

	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != foreign {
		t.Fatalf("pick = (%s,%v), want %s (F4 yields to the starvation bound — INV-queue-6/7); a held foreign job would leave %s to win",
			id, out, foreign, followup)
	}
}

// TestLiveCanaryContinuationIgnoresRefusalCooldown pins F4's cooldown
// exemption (lane-b F4: "one boundary busy-ack must not park the
// continuation"): a refusal cooldown never holds the live canary's own
// queued continuation.
func TestLiveCanaryContinuationIgnoresRefusalCooldown(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixture(t, "rt-x", nil)

	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 2)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)

	clk.Advance(time.Second)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 2)
	o.noteRefused("followup", float64(clk.Now().Unix())+100) // a boundary busy-ack cooldown

	if got := o.selectNext(nil); got == nil || got.JobID != "followup" {
		gotID := "<nil>"
		if got != nil {
			gotID = got.JobID
		}
		t.Fatalf("pick = %s, want followup (the live canary's continuation is exempt from its refusal cooldown — one busy-ack must never park it)", gotID)
	}
}
