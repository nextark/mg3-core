package queue

// R7 (docs/BATCH_RELEASE_PLAN.md): a P1 chain's residency hold covers only the
// card its model is on (the operator's 2026-11-01 rule, scoped per-entry by
// 6e296509 in estimator_stats.go residencyForEntry / sessionActivityOn, not in
// ordering.go). A chain on one card must not hold another card's queue.
//
// TestP1ChainOnOneCardDoesNotHoldTheOther is the GUARD test the plan names: the
// fix already shipped (6e296509, deployed 2026-11-26 12:05), so this pins it
// rather than failing-first. A live P1 chain on the card-1 entry (GPU-A) must not
// keep a P2 batch job queued for the card-2 entry (GPU-B) off its own card; the
// card-2 job dispatches on the next pass. The contrast (a weaker job whose slot
// IS the card-1 entry) stays held, so the hold is proven still to work on its own
// card — the test is not vacuous (revert the scoping to session-wide and the
// card-2 job is held too; remove the hold entirely and the card-1 contrast goes).

import (
	"testing"
	"time"
)

// TestP1ChainOnOneCardDoesNotHoldTheOther (R7, guard for 6e296509): a live P1
// chain on the card-1 entry (GPU-A) does not hold a P2 batch job queued for the
// card-2 entry (GPU-B); the card-2 job dispatches at once. A weaker job whose slot
// is the card-1 entry is still held (the contrast).
func TestP1ChainOnOneCardDoesNotHoldTheOther(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	st := newTempStore(t, "p1-onecard")
	// model-chat's only entry is the card-2 (GPU-B); model-coding's is the card-1 (GPU-A).
	chains := map[string][]string{"model-coding": {"GPU-A"}, "model-chat": {"GPU-B"}}
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	s := newChainSeam()
	lastActive := float64(clk.Now().Unix())
	// THE SCOPED SEAM (6e296509): the live P1 chain is reported ONLY on GPU-A.
	// A session-wide hold would report it on GPU-B too and hold the card-2 queue.
	q.order.residencyFor = func(entry string) ResidencyCost {
		if entry == "GPU-A" {
			return ResidencyCost{Session: "ses-coder", Priority: 1, LastActive: lastActive}
		}
		return ResidencyCost{} // nothing resident on the card-2
	}

	// The card-2's P2 batch job (no session) dispatches at once: the card-1's live
	// P1 chain does not hold the card-2's queue.
	admitQueued(t, q, "svc:bg", "model-chat", 2)
	if got := run(t, q, s); got == "" || lastEntry(t, s) != "GPU-B" {
		t.Fatalf("the card-2 P2 batch job while the card-1 chain is live = %q on %s, want it dispatched on GPU-B (a chain on one card does not hold the other)", got, lastEntry(t, s))
	}

	// The contrast: a weaker job whose slot IS the card-1 entry (GPU-A) is still
	// held by the live P1 chain (the hold works on its own card) — nothing
	// dispatches.
	admitQueued(t, q, "svc:card-1", "model-coding", 3)
	if got := run(t, q, s); got != "" {
		t.Fatalf("the card-1's weaker job must be held by the live P1 chain, got %q dispatched on %s", got, lastEntry(t, s))
	}
}
