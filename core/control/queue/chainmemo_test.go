package queue

import (
	"testing"
	"time"
)

//  / W1+W12 counting pin : a job's chain (its
// persona's declared card chain, or a render job's own declared cards) is a
// function of the job row and nothing else — set once at admission, never
// mutated while queued — so it is a function of the store's jobs revision
// only. The rank used to re-resolve a job's chain on every comparison term
// (the rank's six slot terms, per side of every comparison pair — O(n^2)
// per pass: 480 chainFor calls on a 40-queued-job pass, each a registry
// read) and on every entry-gate and hold check. Now a pass resolves each
// queued job's chain ONCE (refreshChainMemo, at the pass's start, gated on
// the jobs revision) and the comparisons read the memo; a store write
// rebuilds it fresh, exactly as the per-call resolution did.
//
// This pin drives the orderer's own refresh callers (selectWalkSeam's two,
// the estimator's sortedAged a third) at a realistic depth, with a counting
// chain resolver, and asserts the MEMO's invariant:
//
//   - a STABLE pass (no store write) resolves ZERO fresh chains — the memo
//     holds; the O(n^2) comparison fan-out reads it;
//   - a pass after a store write rebuilds the memo ONCE (every queued job's
//     chain, n+1) — the gate is not frozen.
//
// Fails on the old code, where every rank comparison, entry-gate and hold
// check re-resolved the chain fresh: the stable pass made ~2n+ resolutions
// (each job's chain re-read on every comparison term it touched), and the
// post-write pass the same. The "a job's chain is invariant within a pass"
// contract holds because the chain is a pure function of the job row (a
// config read after the registry load), and the memo is rebuilt only when
// the jobs revision moves.
//
// Count-based (not allocation-based), so it holds under -race as well.
func TestChainMemoHoldsAcrossStablePasses(t *testing.T) {
	reg := fixtureRegistry(t)
	st := newTempStore(t, "chainmemo")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	const n = 40
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{"A", "B"} }})
	t.Cleanup(func() { _ = q.Close() })

	var calls int
	q.order.chainFor = func(j Job) []string {
		calls++
		return []string{"A", "B"}
	}
	for i := 0; i < n; i++ {
		admitQueued(t, q, "svc:chainmemo", "model-coding", 3)
	}

	// warm pass: the memo builds for the first time (n resolutions); the
	// canary-defer's pre-rebuild slot reads are the only other fresh reads.
	// We do NOT assert the warm count (it is the one rebuild + the pre-rebuild
	// fallbacks); we assert the STABLE and post-write invariants instead.
	q.order.selectWalkSeam(nil, nil, nil, renderSeam{}, nil, nil, nil)

	// A STABLE pass (no store write): the memo must hold — ZERO fresh
	// chain resolutions. The rank's O(n^2) comparison fan-out reads the
	// memo, not the registry.
	before := calls
	q.order.selectWalkSeam(nil, nil, nil, renderSeam{}, nil, nil, nil)
	if got := calls - before; got != 0 {
		t.Fatalf("a stable pass (no store write) resolved %d fresh chains; the memo must hold the queued set's chains across a pass that changes nothing (the rank's O(n^2) comparison fan-out must read the memo, not re-resolve each job's chain)", got)
	}

	// A store write moves the jobs revision: the memo is stale and the next
	// pass must rebuild it for every queued job (n+1, the new job admitted
	// after the warm pass included). The count is n+1 or n+2 — the extra one
	// is the new job's pre-rebuild slot read in canary-defer (the memo is
	// still stale until the rebuild) — proving the gate is NOT frozen (a
	// frozen gate would keep the pre-write memo at 0), and far below the
	// per-call re-resolution the old code made every pass (~2n here).
	admitQueued(t, q, "svc:chainmemo2", "model-coding", 3)
	before = calls
	q.order.selectWalkSeam(nil, nil, nil, renderSeam{}, nil, nil, nil)
	if got := calls - before; got < n+1 || got > n+2 {
		t.Fatalf("after the store write the pass must rebuild the memo once for every queued job (%d; n+1 or n+2 with the new job's pre-rebuild read); got %d fresh resolutions (a frozen gate keeps the pre-write memo at 0; a per-call re-resolution makes it ~%d)", n+1, got, 2*n)
	}
}
