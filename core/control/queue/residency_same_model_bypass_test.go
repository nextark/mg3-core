package queue

// The same-model free-slot bypass, extended to the residency / sole-P1 KV-hot
// gate (operator ruling 2026-12-06: "this bypass must ONLY apply to same model
// WHEN A (prio 1) present"). The documented principle (2026-12-05) — a same-model
// job with a free engine slot and budget room runs in its own slot — was wired
// into the CANARY gate only (canary_capacity_concurrency_test.go). The
// residency gate kept its own answer: the sole-P1 KV-hot rule (operator
// 2026-11-01) held ANY foreign weaker waiter while a P1 chain was live. A busy
// P1 coder chain never idles, so the measured failure: a P3 256K coder held
// residency_deferred ~2h (live 2026-12-06, job 63fd8cc7) behind a live P1 512K
// coder with two of three engine slots free. The two gates answered the same
// question ("may this job join?") with different answers.
//
// The fix threads the pass's capacity predicate (the busy-but-capable branch of
// entryHasRoom: live load under max_concurrent_jobs, SAME-model occupant, KV
// budget holds) into both residency calls in entrygate.go's deferred(). The
// bypass releases the SOLE-P1 branch ONLY — p1ChainLive fires only while a P1
// chain IS live (d.priority == 1), so the bypass can never fire where no P1 is
// present (the operator's ruling), and the cost rule, band releases and every
// other clause are untouched. A same-model joiner runs in its own engine slot
// and cannot displace the chain's KV.
//
// Every pin here is non-vacuous: removing the bypass (reverting `return
// !bypass` in ordering.go's p1ChainLive branch) flips the answers.

import (
	"testing"
	"time"
)

// bypassHarness builds the orderer for the predicate-level pins (layer 1), the
// same shape residency_defer_test.go uses.
func bypassHarness() *priorityOrderer {
	return &priorityOrderer{
		clock:    NewFakeClock(time.Unix(1_730_000_000, 0)),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-model-coding"} },
	}
}

// TestSameModelBypassReleasesSoleP1Hold pins the operator's ruling at the
// predicate: a foreign P3 waiter under a LIVE sole-P1 chain — the exact shape
// that starved job 63fd8cc7 — is admitted when the pass's capacity predicate
// says the joiner is same-model with a free slot and budget room, and held
// exactly as before when it does not. MUTATION PROOF: removing the bypass
// (`return !bypass` -> `return true`) makes the bypass=true case fail.
func TestSameModelBypassReleasesSoleP1Hold(t *testing.T) {
	t.Parallel()
	now := float64(time.Unix(1_730_000_000, 0).Unix())
	o := bypassHarness()
	live := map[string]residencySlot{
		"entry-model-coding": {session: "ses-p1", costMs: 0, band: 6, priority: 1, lastActive: now},
	}
	p3 := residencyWaiter("w-p3", "ses-p3", 3, now)

	if o.residencyDeferred(p3, now, live, nil, false) != true {
		t.Fatalf("without the bypass a P3 waiter must stay held by the live P1 chain (the 2h-starvation behavior)")
	}
	if o.residencyDeferred(p3, now, live, nil, true) {
		t.Fatalf("with the same-model free-slot bypass the P3 coder must be ADMITTED — its own engine slot cannot displace the P1 chain's KV")
	}
	// The incumbent's own work and P1 contestation are unchanged by the flag.
	own := residencyWaiter("w-own", "ses-p1", 3, now)
	if o.residencyDeferred(own, now, live, nil, true) {
		t.Fatalf("the chain's own work must never be residency-deferred, bypass or not")
	}
	p1 := residencyWaiter("w-p1", "ses-p1b", 1, now)
	if o.residencyDeferred(p1, now, live, nil, true) {
		t.Fatalf("a P1 waiter contests normally, bypass or not")
	}
}

// TestBypassNeverFiresWithoutAP1 pins the operator's "ONLY WHEN A (prio 1)
// present": with no live P1 chain the flag changes nothing — the cost rule and
// the idle-chain release keep their exact answers. The bypass lives INSIDE the
// p1ChainLive branch; these pins prove it cannot leak to other shapes.
func TestBypassNeverFiresWithoutAP1(t *testing.T) {
	t.Parallel()
	now := float64(time.Unix(1_730_000_000, 0).Unix())
	o := bypassHarness()
	p3 := residencyWaiter("w-p3", "ses-p3", 3, now)

	// An idle chain (gap past the window): released either way.
	idle := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 0, band: 6, priority: 1, lastActive: now - residencyChainIdleWindow.Seconds() - 1},
	}
	if o.residencyDeferred(p3, now, idle, nil, true) {
		t.Fatalf("an idle chain releases the waiter with or without the bypass")
	}
	// A live NON-P1 incumbent with a multi-10K cost: the COST rule holds the
	// fresh P3 regardless of the bypass — the bypass touches only the sole-P1
	// branch, never the measured-cost hold.
	costly := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 27027.03, band: residencyCostBand(27027.03), priority: 2, lastActive: now},
	}
	if !o.residencyDeferred(p3, now, costly, nil, true) {
		t.Fatalf("the cost rule must hold a fresh P3 behind a multi-10K incumbent even with the bypass (bypass releases the sole-P1 hold only)")
	}
	if o.residencyDeferred(p3, now, costly, nil, false) != true {
		t.Fatalf("the cost-rule answer must be identical with and without the bypass")
	}
	// No incumbent at all: fail open either way.
	if o.residencyDeferred(p3, now, nil, nil, true) {
		t.Fatalf("without a measurable incumbent the waiter dispatches, bypass or not")
	}
}

// TestBypassReachesTheFallThroughEntry pins p1ChainHeldOn: a foreign P3 whose
// first entry is busy must not fall through onto a live P1 chain's entry —
// unless the capacity predicate says same-model free slot, in which case it
// may take the entry while the chain is live.
func TestBypassReachesTheFallThroughEntry(t *testing.T) {
	t.Parallel()
	now := float64(time.Unix(1_730_000_000, 0).Unix())
	o := bypassHarness()
	defs := map[string]residencySlot{
		"entry-model-coding": {session: "ses-p1", costMs: 0, band: 6, priority: 1, lastActive: now},
	}
	p3 := residencyWaiter("w-p3", "ses-p3", 3, now)
	if !o.p1ChainHeldOn(p3, "entry-model-coding", now, defs, false) {
		t.Fatalf("without the bypass a foreign P3 must not take a live P1 chain's fall-through entry")
	}
	if o.p1ChainHeldOn(p3, "entry-model-coding", now, defs, true) {
		t.Fatalf("with the same-model free-slot bypass the P3 coder may take the fall-through entry")
	}
	// The chain's own session is never held, bypass or not.
	own := residencyWaiter("w-own", "ses-p1", 3, now)
	if o.p1ChainHeldOn(own, "entry-model-coding", now, defs, false) {
		t.Fatalf("the chain's own work must never be held")
	}
}

// TestSameModelCoderJoALiveP1ChainEndToEnd is the operator's acceptance case at
// the dispatch boundary — the ABC example: A = a P1 512K coder live on the card-1
// entry (1 of 3 slots, KV hot), B = a P3 256K coder of the SAME model queued.
// The entry has a free slot and the budget fits (512K + 256K = 768K = the
// declared budget), so B dispatches and both run at once. MUTATION PROOF:
// without the bypass the P3 coder is held residency_deferred (the live
// 63fd8cc7 starvation) and picks nothing.
func TestSameModelCoderJoALiveP1ChainEndToEnd(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := budgetRegistry(t)
	store := newTempStore(t, "bypass-e2e")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{entry} }})
	t.Cleanup(func() { _ = q.Close() })
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}

	// A = the P1 512K coder (persona "big"), live with a hot chain.
	occ := admitSess(t, q, "svc:p1", "big", "ses-p1", 1)
	if _, err := q.markRunning(occ, entry); err != nil {
		t.Fatalf("markRunning occupant: %v", err)
	}
	seam.busy[entry] = true
	seam.load[entry] = 1
	seam.occupant[entry] = occ
	seam.occupants[entry] = []string{occ}

	// The residency feed reports the incumbent as a LIVE P1 chain (its latest
	// activity inside the idle window) — the exact condition that held 63fd8cc7.
	q.order.residencyFor = func(e string) ResidencyCost {
		if e != entry {
			return ResidencyCost{}
		}
		return ResidencyCost{Session: "ses-p1", Known: true, CostMs: 0, Priority: 1, LastActive: float64(clk.Now().Unix())}
	}

	// B = the P3 256K coder (persona "small"), SAME model as the occupant.
	b := admitSess(t, q, "svc:p3", "small", "ses-p3", 3)
	id, out := dispatchBudget(t, q, seam)
	if id != b || out != OfferAccepted {
		t.Fatalf("P3 same-model coder dispatch = (%s,%v), want (%s, OfferAccepted) — a free slot + budget room must admit it past the live P1 chain", id, out, b)
	}

	// The budget boundary (the ABC example's C): with the entry FULL at 768K
	// (512K + 256K), a further 256K coder is refused even though capacity 3 has
	// a spare slot — the budget clause of capacityRoom holds, exactly as the
	// 2026-12-05 directive says ("never two 512K", "at most 512K+256K").
	occ2 := admitSess(t, q, "svc:p3b", "small", "ses-p3b", 3)
	if _, err := q.markRunning(occ2, entry); err != nil {
		t.Fatalf("markRunning occupant2: %v", err)
	}
	seam.load[entry] = 2
	seam.occupants[entry] = []string{occ, occ2}
	c := admitSess(t, q, "svc:third", "small", "ses-c", 3)
	if _, out := dispatchBudget(t, q, seam); out == OfferAccepted {
		t.Fatalf("third 256K over the 768K budget = accepted, want refused (512K+256K+256K = 1M > 768K; capacity alone would admit it)")
	}
	if got := status(t, q, c); got != StatusQueued {
		t.Fatalf("over-budget coder status = %v, want queued", got)
	}
}