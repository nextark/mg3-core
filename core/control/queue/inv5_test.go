package queue

// INV-queue-5 internal: aging is bounded (+1 band once the job has waited its
// band's window W(band), docs/QUEUE_PLAN.md R4), never mints P1, floors at P2,
// and a missing queued_ts reads as age 0 (never due). These need the
// orderer's ageOn() and a store-level queued_ts injection not reachable from
// the external test package.

import (
	"testing"
	"time"
)

// TestInv5MissingQueuedTsReadsAsAgeZero: a queued row whose queued_ts is NULL
// reads as age 0 (no promotion) and is never starved.
func TestInv5MissingQueuedTsReadsAsAgeZero(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	p4 := admitQueued(t, q, "service:persona-m", "model-coding", 4)
	p3 := admitQueued(t, q, "service:persona-m", "model-coding", 3)

	// Clear queued_ts on the older P4 row (missing => age 0).
	if _, err := q.store.db.Exec(`UPDATE jobs SET queued_ts=NULL WHERE job_id=?`, p4); err != nil {
		t.Fatalf("clear queued_ts: %v", err)
	}
	clk.Advance(2 * time.Duration(defaultBandWaits[4]) * time.Second) // past every window

	order := q.Ordered()
	if len(order) == 0 || order[0].JobID != p3 {
		t.Fatalf("missing queued_ts must read as age 0 (no promotion); expected P3 first, got %v", order)
	}
}

// TestInv5AgeProducesExactBandedValues exercises ageOn() for the observable
// bands: a job ages once it has waited W(its band), and only once.
func TestInv5AgeProducesExactBandedValues(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	o := &priorityOrderer{clock: NewFakeClock(base), bw: stubBandWait(defaultBandWaits)}
	cases := []struct {
		prio    int
		windows float64 // elapsed, in multiples of W(prio)
		want    int
	}{
		{1, 10, 1},   // P1 never ages
		{2, 10, 2},   // P2 floored at P2
		{5, 0.99, 5}, // inside the window: no promotion
		{5, 1, 4},    // +1 band at W(5)
		{5, 2, 4},    // still +1 band (capped)
		{5, 10, 4},   // +1 band
		{3, 1, 2},    // +1 band, floors at P2
		{4, 0.99, 4}, // inside the window
		{4, 1, 3},    // +1 band
		{4, 10, 3},   // +1 band
	}
	for _, c := range cases {
		j := Job{Priority: c.prio, QueuedAt: float64(base.Unix())}
		now := float64(base.Unix()) + c.windows*float64(defaultBandWaits[c.prio-1])
		if got := o.ageOn(j, "entry-a", now); got != c.want {
			t.Errorf("ageOn(prio=%d, %.2f windows)=%d, want %d", c.prio, c.windows, got, c.want)
		}
	}
}

// P0 0d DECISION EVIDENCE (2026-11-01) — KEEP the +1 lifetime aging cap
// (INV-queue-5 as implemented), amend nothing about the grace. The bounded
// rule asked: does the cap contribute to the follow-up losing the contested
// pick? Evidence says NO — it can only ever help the continuation:
//
//  1. The lost-follow-up row pair tied at AGED PRIORITY (the pair was
//     queued 21s apart — 062.0 vs 083.0 — but no band window was
//     crossed, so bands=0 for both formulas): the cap is causally absent
//     from the loss (the deciding comparison was tier 6 QueuedAt,
//     062.0 < 083.0, reached because the canary window was dead — see
//     lostfollowup_pair_test.go for the reproduced timeline).
//  2. Monotonicity: the capped formula grants min(bands,1) bands while the
//     the original's cumulative formula grants bands — cumulative is pointwise
//     STRONGER for any aged competitor, so every contested pick the capped
//     formula loses to an aged competitor, cumulative loses too, and
//     cumulative flips additional picks against the continuation. Removing
//     the cap would make the follow-up lose MORE contested picks, not fewer.
//
// TestInv5AgingCapKeepsADueJobOneBand pins evidence 2 behaviorally (the cap
// keeps a long-due competitor one band up; cumulative aging would hand it the
// pick at the first term). Since 2026-11-25 (QUEUE_PLAN R4) aging and the due
// rank are one event — a job ages exactly when its window runs out — so a
// due competitor tied at the aged band wins the due rank above the grace;
// the cap's evidence is pinned against a continuation one band stronger.
// TestInv5AgedBandOutranksGrace pins
// the honest residual: AGING (both formulas identically) outranks a
// within-grace continuation once the competitor crosses one band — that is
// INV-queue-5's designed precedence (aged priority is the first term of the
// the original's dispatch_group_rank; the canary grace is a tiebreak tier below it,
// lane-b §2a), not a cap effect, and no cap decision can change it.

// TestInv5AgingCapKeepsADueJobOneBand: a P5 foreign job that has waited ten
// windows reads aged P4 under the capped formula, and the fresh P3
// within-grace continuation wins the pick. Under the original's cumulative
// formula the competitor would read P2 and win at the aged-priority term:
// the cap is what keeps a long wait from outranking a stronger band.
func TestInv5AgingCapKeepsADueJobOneBand(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixtureWith(t, "rt-x", nil, defaultBandWaits)

	seedQueued(t, st, clk, "aged-foreign", "rt-x", "ses-other", 5)     // t0
	clk.Advance(10 * time.Duration(defaultBandWaits[4]) * time.Second) // ten W(5)

	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 3)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 3)

	clk.Advance(2 * time.Second)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "followup" {
		t.Fatalf("pick = %v, want the P3 continuation (the +1 cap keeps the due P5 competitor at aged P4; cumulative aging would read P2 and beat it)", got)
	}
}

// TestInv5AgedBandOutranksGrace pins the designed residual: a competitor that
// crosses ONE aging band reads a strictly better aged priority and wins
// BEFORE the grace tier — under both the capped and the cumulative formula
// (the first band is identical; the cap is not a factor). This is INV-queue-5
// as designed (aged priority is the original dispatch_group_rank's first term;
// the canary grace is the affinity tiebreak below it) and the band window
// remains the one valve above everything.
func TestInv5AgedBandOutranksGrace(t *testing.T) {
	t.Parallel()
	o, st, clk := ladderFixtureWith(t, "rt-x", nil, defaultBandWaits)

	seedQueued(t, st, clk, "aged-foreign", "rt-x", "ses-other", 3)              // t0
	clk.Advance(time.Duration(defaultBandWaits[2])*time.Second + 5*time.Second) // T = t0+W(3)+5s: one band

	seedQueued(t, st, clk, "turn", "rt-x", "ses-op", 3)
	now := float64(clk.Now().Unix())
	done, ok, err := st.cas("turn",
		`UPDATE jobs SET status='done', tool_followup=1, finished_ts=?, updated_at=? WHERE job_id=? AND status IN `+readyStates,
		now, now, "turn")
	if err != nil || !ok {
		t.Fatalf("complete turn: ok=%v err=%v", ok, err)
	}
	o.recordTurnEnd(done, now)
	seedQueued(t, st, clk, "followup", "rt-x", "ses-op", 3)

	clk.Advance(2 * time.Second)
	if got := o.selectBase(mustRows(t, st), float64(clk.Now().Unix()), nil); got == nil || got.JobID != "aged-foreign" {
		t.Fatalf("pick = %v, want the aged-up competitor (aged P2 > P3 at the FIRST key term — the grace is a tiebreak below aged priority by design, identical under capped and cumulative aging)", got)
	}
}
