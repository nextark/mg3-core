package queue

import (
	"testing"
	"time"
)

//  / W1+W12 counting pin : the measured-residency
// memo is a function of the store's two revisions (a job-row write changes
// the residency's session facts, a telemetry write its measured rates and
// prompt sizes) and of nothing else — the chain liveness the sole-P1 hold
// reads uses the pass's now, never the memo. A unit of work that touches the
// memo more than once per store revision (one dispatch pass refreshes it
// TWICE: the decide pass's defer state at selectWalkSeam and the rank's
// observeRank; the estimator's rank projection a third time) re-runs the
// feed for unchanged data — and the store-backed feed does three sqlite
// reads per chain entry (residencyForEntry). The gate rebuilds only when a
// revision moves.
//
// This pin drives one dispatch pass exactly as the orderer does (a
// selectWalkSeam pass: its defer-state refresh and the rank's refresh) and
// the estimator's rank read (sortedAged's refresh), then a second pass after
// a store write, and counts the feed's calls:
//
//   - the first pass's refreshes together make ONE call per distinct chain
//     entry (2 with the injected 2-entry chain), never one per refresh;
//   - the second pass, after the admit moved rowsRev, rebuilds: +2, proving
//     the gate is not frozen.
//
// Fails on the old code, where every refresh call rebuilt the memo: the
// first pass made 4 feed calls (2 refresh calls × 2 entries), the estimator's
// rank read 2 more, and the post-write pass 4 more (10 total).
//
// Count-based (not allocation-based), so it holds under -race as well.
func TestResidencyMemoBuildsOncePerStoreRevision(t *testing.T) {
	reg := fixtureRegistry(t)
	st := newTempStore(t, "residenmemo")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{"A", "B"} }})
	t.Cleanup(func() { _ = q.Close() })

	var calls int
	q.order.residencyFor = func(entry string) ResidencyCost {
		calls++
		return ResidencyCost{Session: "ses-inc", PrefillTPSEWMA: 925, CostMs: 27027.03, Known: true}
	}
	for i := 0; i < 3; i++ {
		admitQueued(t, q, "svc:memopin", "model-coding", 3)
	}

	// ONE dispatch pass, the orderer's own two refresh callers: the decide
	// pass's defer state (residencyDefers inside selectWalkSeam) and the
	// rank's observeRank (inside selectBase). eligible nil = no chain walk;
	// the refreshes run either way.
	q.order.selectWalkSeam(nil, nil, nil, renderSeam{}, nil, nil, nil)
	if calls != 2 {
		t.Fatalf("after one dispatch pass the residency feed was called %d times; a dispatch pass refreshes the memo twice but the set (2 chain entries) changes only with a store write, so it is built once per pass (2), never once per refresh call (4)", calls)
	}
	// The estimator's rank projection (the overview's third refresh caller):
	// same revision, no rebuild.
	q.order.sortedAged()
	if calls != 2 {
		t.Fatalf("the estimator's rank read (sortedAged -> observeRank) rebuilt the memo for an unchanged store: %d feed calls, want still 2", calls)
	}

	// A store write moves rowsRev: the memo is stale and the next pass
	// rebuilds it — exactly one feed call per entry again.
	admitQueued(t, q, "svc:memopin2", "model-coding", 3)
	q.order.selectWalkSeam(nil, nil, nil, renderSeam{}, nil, nil, nil)
	if calls != 4 {
		t.Fatalf("after the store write the pass must rebuild the memo (2 more feed calls): %d total, want 4 (a frozen memo would still read 2, serving the pre-write residency to a post-write pass; the old per-refresh rebuild would read 10)", calls)
	}
}
