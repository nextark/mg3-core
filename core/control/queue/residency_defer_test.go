package queue

// P1 acceptance pins (plan §P1, convergence cut 2026-11-01): (a) a multi-10K
// incumbent is not displaced by a cheap foreign waiter, (b) a waiter whose
// priority genuinely outweighs displaces, (c) the starvation bound always
// releases, (d) the defer is total-bounded by min(the protected cost, 30s) and
// arms once, plus the below-affinity pin (the residency tier never beats a
// live canary window) and a deterministic mutation-proof contrast (the seam
// off => the cheap waiter dispatches).
//
// Layer 1 pins residencyDeferred's predicate against hand-built defs; layer 2
// pins the end-to-end pick through selectNext with an injected residencyFor
// stub. Every constant under test is the measured ladder (1600/13000/30s).

import (
	"testing"
	"time"
)

// residencyWaiter builds a queued foreign waiter for predicate pins.
func residencyWaiter(jobID, session string, prio int, queuedAt float64) Job {
	return Job{JobID: jobID, Persona: "model-coding", SessionID: session, Priority: prio, QueuedAt: queuedAt}
}

// multi10KDefs is the measured multi-10K incumbent: 25,000 tok at ~925 tok/s
// ≈ 27,027 ms (the measured 27s class), cost band 2 ("only P1 displaces it").
func multi10KDefs() map[string]residencySlot {
	return map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 27027.03, band: residencyCostBand(27027.03)},
	}
}

// midCostDefs is a mid-cost incumbent (5s: band 3, "P1/P2 displace it").
func midCostDefs() map[string]residencySlot {
	return map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 5000, band: residencyCostBand(5000)},
	}
}

// TestResidencyDeferHoldsForeignCheapWaiter (a): a foreign cheap waiter does
// not displace a measurable multi-10K-token incumbent residency. The
// contrasts pin the fail-open surface and double as the deterministic
// mutation proof: with the cost component absent (no defs) the same waiter
// dispatches — so the hold IS the component's effect, not a fixture artifact.
func TestResidencyDeferHoldsForeignCheapWaiter(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	foreign := residencyWaiter("w-foreign", "ses-foreign", 4, now)

	if !o.residencyDeferred(foreign, now, multi10KDefs(), nil, false) {
		t.Fatalf("foreign cheap waiter must defer behind a multi-10K incumbent residency")
	}
	// The incumbent's own queued work destroys nothing (it restores its own
	// residency) and never waits behind its own cost.
	own := residencyWaiter("w-own", "ses-inc", 4, now)
	if o.residencyDeferred(own, now, multi10KDefs(), nil, false) {
		t.Fatalf("the incumbent's own work must never be residency-deferred")
	}
	// An unidentifiable waiter is never deferred (fail open).
	anon := residencyWaiter("w-anon", "", 4, now)
	if o.residencyDeferred(anon, now, multi10KDefs(), nil, false) {
		t.Fatalf("a session-less waiter must never be residency-deferred")
	}
	// Mutation-proof contrast: no measurable residency => the waiter runs.
	if o.residencyDeferred(foreign, now, nil, nil, false) {
		t.Fatalf("without a measurable incumbent the waiter must dispatch (the hold is the component's effect)")
	}
	// A cheap incumbent (the measured 0.5-1.6s class) protects nobody.
	cheap := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 800, band: residencyCostBand(800)},
	}
	if o.residencyDeferred(foreign, now, cheap, nil, false) {
		t.Fatalf("a cheap-class incumbent (band 6) must never defer a waiter")
	}
}

// TestResidencyDeferPriorityOutweighsCost (b): "displace only when the
// waiter's priority/age genuinely outweighs" — the cost never outranks aged
// priority. Band 2 (multi-10K) yields only to aged P1; band 3 (mid) to P1/P2.
func TestResidencyDeferPriorityOutweighsCost(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	cases := []struct {
		name     string
		prio     int
		defs     map[string]residencySlot
		wantHold bool
	}{
		{"P1 displaces the multi-10K class", 1, multi10KDefs(), false},
		{"P2 defers behind the multi-10K class", 2, multi10KDefs(), true},
		{"P4 defers behind the multi-10K class", 4, multi10KDefs(), true},
		{"P2 displaces the mid-cost class", 2, midCostDefs(), false},
		{"P4 defers behind the mid-cost class", 4, midCostDefs(), true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := residencyWaiter("w-"+c.name, "ses-foreign", c.prio, now)
			if got := o.residencyDeferred(w, now, c.defs, nil, false); got != c.wantHold {
				t.Fatalf("residencyDeferred(prio=%d)=%v, want %v", c.prio, got, c.wantHold)
			}
		})
	}
}

// TestResidencyDeferYieldsToStarvationBound (c): policy holds yield to the
// band window (INV-queue-6/7) — a due waiter dispatches regardless of the
// incumbent's cost. The waiter ages to band 4 (the +1 cap), which stays
// no-stronger-than band 2, so only the window's release can free it.
func TestResidencyDeferYieldsToStarvationBound(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	starved := residencyWaiter("w-starved", "ses-foreign", 5, now-float64(defaultBandWaits[4])-100)
	if o.residencyDeferred(starved, now, multi10KDefs(), nil, false) {
		t.Fatalf("a due waiter (W(5)+100s) must never be residency-deferred")
	}
	// Contrast: the same waiter, freshly queued, defers.
	fresh := residencyWaiter("w-fresh", "ses-foreign", 5, now)
	if !o.residencyDeferred(fresh, now, multi10KDefs(), nil, false) {
		t.Fatalf("the fresh waiter must defer (isolating the starvation release above)")
	}
}

// TestResidencyDeferExpiresAtCostBoundOnce (d): the hold's TOTAL per-job span
// is min(the protected cost, residencyDeferBound) and arms exactly once —
// "you never spend more wait than the GPU time protected", and the plan's
// p95 ≤ ~30s fairness bound is hard.
func TestResidencyDeferExpiresAtCostBoundOnce(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	t0 := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}

	t.Run("the protected cost bounds the hold", func(t *testing.T) {
		t.Parallel()
		w := residencyWaiter("w-bound", "ses-foreign", 3, t0)
		if !o.residencyDeferred(w, t0, multi10KDefs(), nil, false) {
			t.Fatalf("t0: must defer (and arm here)")
		}
		if !o.residencyDeferred(w, t0+26, multi10KDefs(), nil, false) {
			t.Fatalf("t0+26s: still inside the 27.03s protected-cost bound")
		}
		if o.residencyDeferred(w, t0+28, multi10KDefs(), nil, false) {
			t.Fatalf("t0+28s: the hold must have expired (27.03s bound; single arm — a re-arm at +26 would still hold here)")
		}
	})

	t.Run("the 30s p95 bound caps larger costs", func(t *testing.T) {
		t.Parallel()
		huge := map[string]residencySlot{
			"entry-model-coding": {session: "ses-inc", costMs: 60000, band: residencyCostBand(60000)},
		}
		w := residencyWaiter("w-cap", "ses-foreign", 3, t0)
		if !o.residencyDeferred(w, t0, huge, nil, false) {
			t.Fatalf("t0: must defer (and arm here)")
		}
		if !o.residencyDeferred(w, t0+29, huge, nil, false) {
			t.Fatalf("t0+29s: still inside the 30s bound")
		}
		if o.residencyDeferred(w, t0+31, huge, nil, false) {
			t.Fatalf("t0+31s: the 30s p95 bound must cap a 60s cost")
		}
	})
}

// TestResidencyDeferEligibilityAndLiveCanaryExempt: a pick that would run on
// another entry displaces nothing (never deferred), and the live canary's
// queued work never waits behind cost (P0's contested-pick acceptance is
// sacred — the cost component sits below affinity).
func TestResidencyDeferEligibilityAndLiveCanaryExempt(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	w := residencyWaiter("w-elig", "ses-foreign", 4, now)
	otherEntry := func(j Job, entry string) bool { return false }
	if o.residencyDeferred(w, now, multi10KDefs(), otherEntry, false) {
		t.Fatalf("a job that would run on another entry displaces nothing and must not defer")
	}

	// The live canary's own queued work: establish the canary anchor for
	// ses-canary on the entry (the P0 recordPick/recordTurnEnd map shape) and
	// expect the bypass.
	o.initRankMapsLocked()
	o.canarySession = map[string]string{"entry-model-coding": "ses-canary"}
	o.canaryAt = map[string]float64{"entry-model-coding": now}
	o.turnEndAt = map[string]float64{"entry-model-coding": now}
	canaryWork := residencyWaiter("w-canary", "ses-canary", 4, now)
	if o.residencyDeferred(canaryWork, now+1, multi10KDefs(), nil, false) {
		t.Fatalf("the live canary's queued work must never wait behind residency cost")
	}
}

// TestResidencyCostBandLiterals pins the measured ladder's band boundaries.
func TestResidencyCostBandLiterals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		costMs float64
		band   int
	}{
		{0, 6}, {800, 6}, {1600, 6}, // the measured cheap class: never protected
		{1601, 3}, {5000, 3}, {12999, 3}, // mid cost: P1/P2 displace
		{13000, 2}, {27027.03, 2}, {60000, 2}, // multi-10K class: only P1
	}
	for _, c := range cases {
		if got := residencyCostBand(c.costMs); got != c.band {
			t.Errorf("residencyCostBand(%v)=%d, want %d", c.costMs, got, c.band)
		}
	}
	if residencyDeferBound != 30*time.Second {
		t.Fatalf("the plan's p95 bound must stay 30s, got %v", residencyDeferBound)
	}
}

// TestP1ChainHoldKeepsSoleP1KVHot pins the operator's 2026-11-01 rule: while a
// sole P1 chain is live on the entry, foreign lower-priority waiters never
// displace its residency — REGARDLESS of measured cost. This closes the
// measured failure: P3 persona-p jobs slipped into a sole P1 session's 12-100s
// turn gaps and forced per-turn KV re-reads (the small-context chain was
// outside every cost band).
func TestP1ChainHoldKeepsSoleP1KVHot(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	// Live P1 chain with NO usable cost measurement (band 6 protects nothing
	// under the cost rule) — the chain rule must carry it alone.
	live := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 0, band: 6, priority: 1, lastActive: now},
	}
	p3 := residencyWaiter("w-p3", "ses-foreign", 3, now)
	if !o.residencyDeferred(p3, now, live, nil, false) {
		t.Fatalf("a P3 waiter must never displace a live P1 chain's hot KV")
	}
	p2 := residencyWaiter("w-p2", "ses-foreign", 2, now)
	if !o.residencyDeferred(p2, now, live, nil, false) {
		t.Fatalf("a P2 waiter must never displace a live P1 chain's hot KV")
	}
	p1 := residencyWaiter("w-p1", "ses-foreign", 1, now)
	if o.residencyDeferred(p1, now, live, nil, false) {
		t.Fatalf("a P1 waiter must contest normally, never wait behind the chain hold")
	}
	own := residencyWaiter("w-own", "ses-inc", 3, now)
	if o.residencyDeferred(own, now, live, nil, false) {
		t.Fatalf("the incumbent chain's own work must never be residency-deferred")
	}
	// The hold expires when the chain goes idle (gap past the window).
	idle := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 0, band: 6, priority: 1, lastActive: now - residencyChainIdleWindow.Seconds() - 1},
	}
	if o.residencyDeferred(p3, now, idle, nil, false) {
		t.Fatalf("an idle chain (gap past residencyChainIdleWindow) must not hold foreign work")
	}
	// The starvation bound releases only a waiter of the chain's band (B11,
	// 2026-11-17 12:18: a starved P4 took the card at the operator's ESC): a
	// weaker starved waiter stays held while the chain is live, and goes
	// when it idles.
	starved := residencyWaiter("w-starved", "ses-foreign", 3, now-float64(defaultBandWaits[2])) // waited W(3)
	if !o.residencyDeferred(starved, now, live, nil, false) {
		t.Fatalf("a starved weaker waiter must stay held by a live P1 chain")
	}
	if o.residencyDeferred(starved, now, idle, nil, false) {
		t.Fatalf("a starved waiter must go once the chain is idle")
	}
}

// TestResidencyFeedCarriesChainLiveness: the cost surface carries the chain's
// priority and last-activity from the jobs ledger even when no cost
// measurement exists — the chain hold's liveness signal.
func TestResidencyFeedCarriesChainLiveness(t *testing.T) {
	t.Parallel()
	st := newTempStore(t, "chainliveness")
	j := Job{JobID: "gen-1", Persona: "model-coding", SessionID: "ses-x", Priority: 1, Status: StatusDone}
	if err := st.insert(j, 3); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := st.recordTelemetry("gen-1", feedTim(25000, 925)); err != nil {
		t.Fatalf("recordTelemetry: %v", err)
	}
	got := st.residencyForEntry(feedCard)
	if got.Session != "ses-x" {
		t.Fatalf("session = %q, want ses-x", got.Session)
	}
	if got.Priority != 1 {
		t.Fatalf("chain priority = %d, want 1", got.Priority)
	}
	if got.LastActive <= 0 {
		t.Fatalf("chain lastActive = %v, want > 0", got.LastActive)
	}
}

// residencyStub is the injected measured feed for end-to-end pins: one
// multi-10K incumbent residency (ses-inc, ~27s expected re-prefill).
func residencyStub(entry string) ResidencyCost {
	return ResidencyCost{Session: "ses-inc", PromptTokens: 25000, PrefillTPSEWMA: 925, CostMs: 27027.03, Known: true}
}

// TestResidencyPickProtectsIncumbentEndToEnd (a) through selectNext: with a
// measurable multi-10K incumbent, a foreign cheap waiter alone picks NOTHING
// (deferred), and the incumbent's own queued work picks first. The seam-off
// contrast is the deterministic mutation proof: remove the cost component and
// the foreign waiter dispatches.
func TestResidencyPickProtectsIncumbentEndToEnd(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	st := newTempStore(t, "residency-e2e")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	q.order.residencyFor = residencyStub

	// Only the foreign cheap waiter is queued: the hold keeps the pick empty.
	admitSess(t, q, "svc:foreign", "model-coding", "ses-foreign", 4)
	if got := q.order.selectNext(nil); got != nil {
		t.Fatalf("the foreign waiter must be residency-deferred; picked %s instead", got.JobID)
	}

	// The incumbent's own work destroys nothing and picks immediately.
	own := admitSess(t, q, "svc:own", "model-coding", "ses-inc", 4)
	if got := q.order.selectNext(nil); got == nil || got.JobID != own {
		t.Fatalf("the incumbent's own work must pick first, got %v", got)
	}

	// MUTATION-PROOF CONTRAST: the same queue with the cost component off
	// dispatches the foreign waiter — the defer above is the component's
	// effect, not a fixture artifact.
	q.order.residencyFor = nil
	if got := q.order.selectNext(nil); got == nil {
		t.Fatalf("with the residency component off the foreign waiter must dispatch (contrast)")
	}
}

// TestResidencyRankYieldsToCanaryWindow pins "below affinity": the residency
// tier and the residency defer can never beat a live canary window. A
// canary-session follow-up (queued LATER — losing FIFO and residency) wins the
// pick over the incumbent's own earlier job purely on the canary tier.
func TestResidencyRankYieldsToCanaryWindow(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	st := newTempStore(t, "residency-affinity")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	q.order.residencyFor = residencyStub

	// Establish the canary: the canary session's tool turn completes now
	// (recordTurnEnd at t0 — the P0 machinery, real flow).
	canaryTurn := admitSess(t, q, "svc:canary", "model-coding", "ses-canary", 4)
	completeToolTurn(t, q, canaryTurn)

	// The incumbent's own job queues first (cost 0, wins FIFO), then the
	// canary session's follow-up (foreign to the stub incumbent: cost 27027,
	// loses FIFO). Only the canary tier can flip this pick.
	clk.Advance(time.Second)
	own := admitSess(t, q, "svc:own", "model-coding", "ses-inc", 4)
	clk.Advance(time.Second)
	followup := admitSess(t, q, "svc:follow", "model-coding", "ses-canary", 4)

	if got := q.order.selectNext(nil); got == nil || got.JobID != followup {
		t.Fatalf("the live canary's follow-up must win over residency+FIFO (below-affinity), got %v (own was %s)", got, own)
	}
}

// TestP1ChainHoldHoldsAWaiterWithNoSession: the sole-P1 KV-hot rule read a
// waiter with no session as "unknown identity" and let it through. In mg3
// only the coder sends a session, so every mind, background and producer job
// was exempt (2026-11-17: P2-P4 `persona-m-mind` and P4 background jobs ran
// 36-234 s on the card-1 in a P1 coder's gaps). A job with no session is foreign
// to the chain like any other; the cost rule still weighs identified waiters
// only.
func TestP1ChainHoldHoldsAWaiterWithNoSession(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_730_000_000, 0)
	now := float64(base.Unix())
	o := &priorityOrderer{
		clock:    NewFakeClock(base),
		bw:       stubBandWait(defaultBandWaits),
		chainFor: func(j Job) []string { return []string{"entry-" + j.Persona} },
	}
	live := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 0, band: 6, priority: 1, lastActive: now},
	}
	idle := map[string]residencySlot{
		"entry-model-coding": {session: "ses-inc", costMs: 0, band: 6, priority: 1, lastActive: now - residencyChainIdleWindow.Seconds() - 1},
	}
	for _, prio := range []int{2, 4, 5} {
		bare := residencyWaiter("w-bare", "", prio, now)
		if !o.residencyDeferred(bare, now, live, nil, false) {
			t.Fatalf("a P%d waiter with no session must not displace a live P1 chain's hot KV", prio)
		}
		if o.residencyDeferred(bare, now, idle, nil, false) {
			t.Fatalf("a P%d waiter with no session goes once the chain is idle", prio)
		}
	}
	if o.residencyDeferred(residencyWaiter("w-bare-p1", "", 1, now), now, live, nil, false) {
		t.Fatalf("a P1 waiter with no session contests normally")
	}
	if !o.residencyDeferred(residencyWaiter("w-starved", "", 4, now-1900), now, live, nil, false) {
		t.Fatalf("a starved weaker waiter with no session stays held by a live P1 chain (B11)")
	}
	// The cost rule is unchanged: it never holds a waiter with no session.
	if o.residencyDeferred(residencyWaiter("w-bare", "", 4, now), now, multi10KDefs(), nil, false) {
		t.Fatalf("the cost rule must not hold a waiter with no session (fail open)")
	}
}

// TestP1ChainHoldCoversAFallThroughEntry pins the rule on the entry a job
// would actually take: a weaker job whose first entry is busy does not fall
// through onto a live P1 chain's entry; it takes its own entry when that
// frees, and the P1 chain's entry once the chain is idle. Most persona chains
// reach the coder's card as their second entry.
func TestP1ChainHoldCoversAFallThroughEntry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	st := newTempStore(t, "p1-fallthrough")
	chains := map[string][]string{"model-coding": {"GPU-A"}, "model-chat": {"GPU-B", "GPU-A"}}
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	s := newChainSeam()
	lastActive := float64(clk.Now().Unix())
	q.order.residencyFor = func(entry string) ResidencyCost {
		if entry != "GPU-A" {
			return ResidencyCost{}
		}
		return ResidencyCost{Session: "ses-coder", Priority: 1, LastActive: lastActive}
	}

	s.busy["GPU-B"] = true
	admitQueued(t, q, "svc:bg", "model-chat", 4)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick = %s on %s, want none (its own entry is busy and the other is a live P1 chain's)", got, lastEntry(t, s))
	}
	admitSess(t, q, "svc:sess", "model-chat", "ses-other", 3)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick = %s, want none (a weaker session's job does not fall through onto the P1 chain's entry either)", got)
	}

	// The chain goes idle: the waiting work may take its entry.
	clk.Advance(residencyChainIdleWindow + time.Second)
	got := run(t, q, s)
	if got == "" || lastEntry(t, s) != "GPU-A" {
		t.Fatalf("pick = %q, want a waiting job on GPU-A once the P1 chain is idle", got)
	}
}

// A memo is stamped with the revision of the rows it was built from. A pass
// that read its rows, then lost the race to an admission, used to stamp the
// residency memo with the later revision: the next pass kept a memo that did
// not know the new job's entry, and the sole-P1 hold never saw it.
func TestAMemoBuiltAfterAWriteKnowsTheNewJobsEntry(t *testing.T) {
	t.Parallel()
	reg := fixtureRegistry(t)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, newTempStore(t, "memorev"), Options{Clock: clk,
		ChainFor: func(Job) []string { return []string{"B"} }})
	t.Cleanup(func() { _ = q.Close() })
	now := float64(clk.Now().Unix())
	q.order.residencyFor = func(string) ResidencyCost {
		return ResidencyCost{Session: "ses-p1", Known: true, CostMs: 500, Priority: 1, LastActive: now - 10}
	}
	stale, err := q.store.listQueued() // a pass reads its rows: none yet
	if err != nil || len(stale) != 0 {
		t.Fatalf("fixture: %v %v", stale, err)
	}
	admitQueued(t, q, "svc:x", "model-coding", 3) // an admission lands
	q.order.residencyDefers(stale)             // the pass goes on with the rows it read
	cur, err := q.store.listQueued()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.order.residencyDefers(cur)["B"]; !ok { // the next pass
		t.Fatal("the next pass has no residency state for the new job's entry: the memo passed for current")
	}
}
