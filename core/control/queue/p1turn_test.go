package queue

import (
	"testing"
	"time"
)

func TestP1TurnKeepsToolFollowupThenHandsOffToOlderSession(t *testing.T) {
	t.Parallel()
	q, seam, clk := gapHarness(t, defaultBandWaits)
	q.order.p1 = newP1Turns(true)
	a1 := admitSess(t, q, "a1", "model-coding", "A", 1)
	if got := run(t, q, seam); got != a1 {
		t.Fatalf("first = %q, want A", got)
	}
	clk.Advance(10 * time.Second)
	b := admitSess(t, q, "b1", "model-coding", "B", 1)
	clk.Advance(time.Second)
	admitSess(t, q, "c1", "model-coding", "C", 1)
	endTurn(t, q, seam, a1, "GPU-A")
	clk.Advance(12 * time.Second)
	if got := run(t, q, seam); got != "" {
		t.Fatalf("short tool gap went to %q", got)
	}
	a2 := admitSess(t, q, "a2", "model-coding", "A", 1)
	if got := run(t, q, seam); got != a2 {
		t.Fatalf("follow-up = %q, want A", got)
	}
	clk.Advance(278 * time.Second) // 301 from A's first accept; B still not due.
	endTurn(t, q, seam, a2, "GPU-A")
	admitSess(t, q, "a3", "model-coding", "A", 1)
	if got := run(t, q, seam); got != b {
		t.Fatalf("expired turn = %q, want B", got)
	}
}

// TestP1CrossRuntimeRotationWaitsTheReloadCost: the 2026-12-09 live incident —
// chooseP1's rotate path ranked a DIFFERENT-runtime P1 job (an model-1 512K
// coder on the model-q card) over a protected same-band incumbent (the model-s
// / model-q coder mid-session) the moment the incumbent had no queued job of
// its own, because the rotate path carried no reload-cost term. The fix
// differentiates the two cases the operator named: SAME model (the loaded
// runtime, or a same-runtime follow-up) rotates freely; a DIFFERENT
// model/runtime (a full stop+load flip) waits the entry's reload-cost grace
// over a recent protected incumbent. The incumbent's OWN follow-up is never
// held (the grace bars the flip, not the incumbent's work), and the grace
// lapses when the incumbent goes cold (its band window — the due branch —
// still caps every hold, so the grace never outruns fairness).
func TestP1CrossRuntimeRotationWaitsTheReloadCost(t *testing.T) {
	t.Parallel()
	// The loaded runtime model-q has a P1 whose turn ended (a tool gap) 50 s
	// ago — inside the reload-cost grace, on a warm entry. now=200, grace=120.
	now := 200.0
	grace := 120.0                   // the entry's measured/cool-off reload cost
	warm := entryP1{lastActive: 150} // the model-q P1's last turn activity
	// A queued P1 job for a DIFFERENT runtime (the flip).
	cross := p1Candidate{job: "cross", owner: "B", runtime: "model-1", queued: 190}
	// A queued P1 job for the SAME runtime (no reload: the model is loaded).
	same := p1Candidate{job: "same", owner: "C", runtime: "model-q", queued: 190}
	// The incumbent's OWN follow-up (same runtime, same conversation).
	own := p1Candidate{job: "own", owner: "A", runtime: "model-q", queued: 195}
	taken := p1Turn{owner: "A", runtime: "model-q", start: 100, end: 150, tool: true}
	// The two cases the operator named: same model (the loaded runtime) vs a
	// different model/runtime (a full reload flip).
	if got, why := chooseP1([]p1Candidate{same}, taken, warm, "model-q", now, 300, grace, false); got != "same" || why != "rotate" {
		t.Fatalf("same runtime = %q/%q, want same/rotate (no reload cost, rotates freely)", got, why)
	}
	if got, why := chooseP1([]p1Candidate{cross}, taken, warm, "model-q", now, 300, grace, false); got != "" || why != "cross_ready" {
		t.Fatalf("different runtime = %q/%q, want (empty)/cross_ready (the flip waits the reload cost)", got, why)
	}
	// The incumbent's OWN follow-up is never held — the grace bars the flip,
	// not the owner's own work.
	if got, why := chooseP1([]p1Candidate{cross, own}, taken, warm, "model-q", now, 300, grace, false); got != "own" || why != "continue" {
		t.Fatalf("own follow-up = %q/%q, want own/continue", got, why)
	}
	// On a WARM resident entry (the loaded runtime still standing) the same
	// holds: the owner's follow-up wins over the cross-runtime job — a flip
	// would stop+load over the live/recent P1.
	if got, why := chooseP1([]p1Candidate{cross, own}, taken, warm, "model-q", now, 300, grace, false); got != "own" || why != "continue" {
		t.Fatalf("own follow-up, warm resident = %q/%q, want own/continue", got, why)
	}
	// On a TRULY empty entry (nothing loaded, no recent P1 activity) a flip pays
	// no reload, so it is allowed — the different-runtime job takes it (the
	// owner's follow-up is protected only by the short tool gap, not the
	// reload-cost grace, which has nothing to protect).
	empty := p1Turn{owner: "A", runtime: "model-q", start: 100, end: 150, tool: true}
	if got, why := chooseP1([]p1Candidate{cross, own}, empty, entryP1{}, "", now, 300, grace, false); got != "cross" || why != "rotate" {
		t.Fatalf("empty entry flip = %q/%q, want cross/rotate (nothing loaded, a flip pays no reload)", got, why)
	}
	// The grace lapses when the loaded runtime goes cold (its P1 activity is
	// past the cost): the different-runtime job then rotates.
	cold := entryP1{lastActive: 20}
	if got, why := chooseP1([]p1Candidate{cross}, taken, cold, "model-q", now, 300, grace, false); got != "cross" || why != "rotate" {
		t.Fatalf("cold incumbent = %q/%q, want cross/rotate (the grace lapsed)", got, why)
	}
	// D38 (2026-12-09, the 19:02 live flip), AMENDED 2026-12-12 (the ratified
	// rule, operator 2026-12-12): the due branch HONORS the cross-hold, and the
	// challenger's band window RELEASES the grace term — whichever comes first.
	// A due cross-runtime job over a WARM, NON-LIVE incumbent flips at its
	// window (the 21:17 starvation fix: it no longer starves until the entry
	// goes quiet). A due cross-runtime job over a LIVE generation stays held
	// (the live half of D38 stands: the window never interrupts a generating
	// turn).
	warmNow := entryP1{lastActive: 450}                                              // warm at now=500
	dueCross := p1Candidate{job: "cross", owner: "B", runtime: "model-1", queued: 200} // 300 s old at now=500
	dueTurn := p1Turn{owner: "A", runtime: "model-q", start: 400, end: 450, tool: true}
	if got, why := chooseP1([]p1Candidate{dueCross}, dueTurn, warmNow, "model-q", 500, 300, grace, false); got != "cross" || why != "due" {
		t.Fatalf("due cross over a warm non-live incumbent = %q/%q, want cross/due (the window releases the grace term, the 21:17 fix)", got, why)
	}
	// The live contrast: a due cross-runtime job over a LIVE generation stays
	// held (cross_ready) — the window does not interrupt a generating turn.
	liveNow := entryP1{live: true, lastActive: 450}
	if got, why := chooseP1([]p1Candidate{dueCross}, dueTurn, liveNow, "model-q", 500, 300, grace, false); got != "" || why != "cross_ready" {
		t.Fatalf("due cross over a LIVE incumbent = %q/%q, want (empty)/cross_ready (the live half of D38 stands)", got, why)
	}
	// A due SAME-runtime job is never cross-held (no reload to pay): the
	// fairness window for same-model work is unchanged.
	dueSame := p1Candidate{job: "same", owner: "B", runtime: "model-q", queued: 200}
	if got, why := chooseP1([]p1Candidate{dueSame}, dueTurn, warmNow, "model-q", 500, 300, grace, false); got != "same" || why != "due" {
		t.Fatalf("due same-runtime over a warm incumbent = %q/%q, want same/due (the window stands for same-model work)", got, why)
	}
	// The hold is bounded: once the incumbent has gone cold past the reload
	// cost, the due cross-runtime job flips.
	coldNow := entryP1{lastActive: 350} // 150 s old at now=500, past the 120 s grace
	if got, why := chooseP1([]p1Candidate{dueCross}, dueTurn, coldNow, "model-q", 500, 300, grace, false); got != "cross" || why != "due" {
		t.Fatalf("due cross over a cold incumbent = %q/%q, want cross/due (the grace lapsed, the flip proceeds)", got, why)
	}
	// A no-cost entry (crossGrace 0: a remote slot, a hand-built orderer) keeps
	// the rotate path exactly as before — the different-runtime job rotates.
	if got, why := chooseP1([]p1Candidate{cross}, taken, warm, "model-q", now, 300, 0, false); got != "cross" || why != "rotate" {
		t.Fatalf("no-cost cross = %q/%q, want cross/rotate (no reload cost, no grace)", got, why)
	}
}

// TestP1CrossRuntimeHeldIsRuntimeRelative: the grace is the LOADED RUNTIME's
// P1 activity — a different-runtime candidate is held only against a runtime
// that has a P1 active on ANY of its slots (a live turn, the strongest, or a
// recent accept/turn end inside the grace). Same-runtime candidates are never
// held (the model bypass: no reload to pay); an empty or unloaded entry holds
// nothing.
func TestP1CrossRuntimeHeldIsRuntimeRelative(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, loaded, cand string
		st                 entryP1
		now                float64
		held               bool
	}{
		{"no loaded runtime holds nothing", "", "model-1", entryP1{lastActive: 150}, 200, false},
		{"a loaded runtime with no P1 holds nothing", "model-q", "model-1", entryP1{}, 200, false},
		{"the loaded runtime's own work is never held (no reload)", "model-q", "model-q", entryP1{lastActive: 150}, 200, false},
		{"a P1 active within the grace holds a different runtime", "model-q", "model-1", entryP1{lastActive: 150}, 200, true},
		{"a cold P1 (past the grace) holds nothing", "model-q", "model-1", entryP1{lastActive: 20}, 200, false},
		{"a live P1 turn is the hottest state: held", "model-q", "model-1", entryP1{live: true}, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := crossRuntimeHeld(tc.st, tc.loaded, tc.cand, 0, tc.now, 300, 120); got != tc.held {
				t.Fatalf("held = %v, want %v", got, tc.held)
			}
		})
	}
}

// TestP1CrossRuntimeHeldHoldsALiveSiblingAtZeroGrace is review 2026-12-11
// blocker 3: a fairness-driven batch completion zeroes the entry's cross grace
// (planP1 reads batchCompletedFor → crossGrace 0), and the post-completion
// release must NOT disable the live-sibling check. The old crossRuntimeHeld
// returned false for crossGrace<=0 BEFORE reading st.live, so accepting two P1
// jobs on an entry and completing only the fairness job let a foreign due waiter
// flip runtime B while A's sibling was still live. A LIVE different-runtime P1 on
// the loaded runtime is the hottest hold and stands at ANY grace, zero included;
// only the post-completion TIME window (lastActive within the grace) is what a
// zero grace stands down.
func TestP1CrossRuntimeHeldHoldsALiveSiblingAtZeroGrace(t *testing.T) {
	t.Parallel()
	// A live different-runtime P1 holds at zero grace (the fairness release
	// zeroes the grace but must never interrupt a generating sibling).
	if !crossRuntimeHeld(entryP1{live: true}, "model-q", "model-1", 0, 200, 300, 0) {
		t.Fatal("a live different-runtime P1 must hold at zero grace (blocker 3: the fairness release must not disable the live-sibling check)")
	}
	// A live same-runtime P1 is never cross-held (no reload to pay), even at
	// zero grace — the live hold is runtime-relative like the rest.
	if crossRuntimeHeld(entryP1{live: true}, "model-q", "model-q", 0, 200, 300, 0) {
		t.Fatal("a same-runtime live P1 is never cross-held (no reload to pay)")
	}
	// With no live sibling, zero grace stands the post-completion time window
	// down exactly as before: a recent-but-not-live activity does not hold.
	if crossRuntimeHeld(entryP1{lastActive: 199}, "model-q", "model-1", 0, 200, 300, 0) {
		t.Fatal("a non-live recent activity must not hold at zero grace (the release stands the time window down)")
	}
	// A positive grace still holds a recent activity (unchanged behavior).
	if !crossRuntimeHeld(entryP1{lastActive: 199}, "model-q", "model-1", 0, 200, 300, 120) {
		t.Fatal("a recent activity holds within a positive grace (unchanged)")
	}
}

// TestReloadCostGraceIsTheLargerOfMeasuredAndCooloff: the entry's grace is the
// LARGER of the measured median switch time and the card's flip cool-off — a
// wrong flip is never cheaper than the wait it imposes, and a card that has no
// measured switch yet (a fresh log) is not "cheap" (it reads its cool-off, or
// the 120 s floor when unconfigured).
// TestP1MultiSlotActivityStandsAgainstAFlip is the multi-slot correctness case
// (operator 2026-12-09: the model-q4 updates — "the same-model bypass,
// different-model prio as long as any slot has P1 active"). A capacity-N entry
// carries two P1 conversations on its slots. The second conversation's accept
// REPLACES the entry's single tracked owner record, so the first conversation's
// live turn — and its (more recent) turn end — must still stand against a
// different-model flip through the entry's aggregated activity, not the stale
// tracked owner.
//
// Non-vacuous: with the old single-owner read, the tracked owner (B) has ended
// and its end is older than the reload-cost grace, so the flip would rotate
// (the card flips) even though the peer slot's P1 (A) was active until just now.
// The aggregate state keeps the flip held.
func TestP1MultiSlotActivityStandsAgainstAFlip(t *testing.T) {
	t.Parallel()
	p := newP1Turns(true)
	entry := "GPU-A"
	a := Job{JobID: "a", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "A", QueuedAt: 990}
	b := Job{JobID: "b", Persona: "model-coding", Priority: 1, ExecutedEntry: entry, SessionID: "B", QueuedAt: 995}

	// Slot 1: A is accepted and generating.
	p.accept(a, 999.0, "model-q", 512000)
	// Slot 2: B is accepted — it replaces A's tracked owner record on the entry.
	p.accept(b, 999.5, "model-q", 512000)
	if owner, _ := p.snapshot(entry, "", 1000.0); owner.owner != "B" {
		t.Fatalf("tracked owner after B's accept = %q, want B (A's record is replaced on a multi-slot entry)", owner.owner)
	}
	// Both slots are active: the entry's state is live.
	if st := p.entryState(entry, 1000.0); !st.live {
		t.Fatal("entry state not live with both slots generating")
	}

	// B's turn ends; A is STILL generating on its slot. The tracked owner (B) is
	// now ended, but the entry still has P1 active — the peer slot's turn.
	p.end(b, 1000.0)
	if st := p.entryState(entry, 1001.0); !st.live {
		t.Fatal("entry state not live: A is still generating on its slot (the tracked owner B has ended)")
	}

	// A's turn ends AFTER B's (the longer generation). The entry just freed, its
	// runtime still warm. The tracked owner record is B (end 1000, stale); the
	// most recent P1 activity across the slots is A's end (1005).
	p.end(a, 1005.0)
	if owner, _ := p.snapshot(entry, "", 1012.0); owner.owner != "B" || owner.end != 1000.0 {
		t.Fatalf("tracked owner = (%q, end %g), want (B, 1000) — the stale record the old read used", owner.owner, owner.end)
	}
	st := p.entryState(entry, 1012.0)
	if st.live {
		t.Fatal("entry state live after both slots ended")
	}
	if st.lastActive != 1005.0 {
		t.Fatalf("lastActive = %g, want 1005 (A's end — the most recent across slots, not the tracked owner's 1000)", st.lastActive)
	}

	// At now=1012 with a 10 s reload-cost grace: the tracked owner's end (1000)
	// is 12 s old — past the grace, so the OLD read would let the flip rotate.
	// The aggregate state (1005, 7 s old) keeps the different-model job held.
	const grace = 10.0
	const now = 1012.0
	if !crossRuntimeHeld(st, "model-q", "model-1", 0, now, 300, grace) {
		t.Fatal("a different-model P1 must be held while any slot's P1 was active until just now (the aggregate activity stands)")
	}
	if crossRuntimeHeld(st, "model-q", "model-q", 0, now, 300, grace) {
		t.Fatal("the same-model job is never cross-held (no reload to pay — the bypass)")
	}
}

// TestReloadCostGraceIsTheMeasuredCostFlooredAtFortyFive: the entry's grace is the
// LARGER of the measured median switch time and the 45 s absent-cost floor — a
// wrong flip is never cheaper than the wait it imposes, a measured cost BELOW
// the floor is raised to the floor (the card-1 case: 0.6 s measured, the floor
// decides), and a measured cost ABOVE the floor is used (the card-2 model-1 case:
// 62.2 s). The card's flip_cooloff_secs is no longer a term (CORE_REQUESTS
// 2026-12-10 L315: it stays the arbiter's own per-card flip cool-off,
// untouched); the floor is 45 on the operator's 2026-12-11 ruling over the
// measured switch evidence (every card-1 runtime medians 0.57-0.58 s, max 1.1 s).
func TestReloadCostGraceIsTheMeasuredCostFlooredAtFortyFive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		median float64
		want   float64
	}{
		{"no measured switch reads the 45 s floor", 0, 45},
		{"a measured cost below the floor is raised to the floor", 9.4, 45},
		{"a measured cost above the floor is used", 62.2, 62.2},
		{"a large measured cost is used", 212, 212},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := reloadCostGrace(tc.median); got != tc.want {
				t.Fatalf("grace = %g, want %g", got, tc.want)
			}
		})
	}
}

func TestP1TurnsColdRuntimeWaitsForARealBoundary(t *testing.T) {
	t.Parallel()
	taken := p1Turn{owner: "A", start: 100, end: 110, tool: true}
	a := p1Candidate{job: "a", owner: "A", runtime: "model-q", queued: 115}
	b := p1Candidate{job: "b", owner: "B", runtime: "model-q", queued: 105}
	c := p1Candidate{job: "c", owner: "C", runtime: "excluded_runtime", queued: 101}
	for _, tc := range []struct {
		name           string
		rows           []p1Candidate
		now            float64
		winner, reason string
	}{
		{"continued tool work", []p1Candidate{c, b, a}, 120, "a", "continue"},
		{"gap expires; choose ready warm peer", []p1Candidate{c, b}, 130, "b", "rotate"},
		{"cold blocked while warm peer is viable", []p1Candidate{b, c}, 175, "b", "rotate"},
		{"drained warm cohort can switch", []p1Candidate{c}, 130, "c", "rotate"},
		{"due cold job wins at boundary", []p1Candidate{c, b, a}, 401, "c", "due"},
		{"expiry gives warm peer a turn", []p1Candidate{a, {job: "fresh", owner: "B", runtime: "model-q", queued: 395}}, 400, "fresh", "rotate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, why := chooseP1(tc.rows, taken, entryP1{}, "model-q", tc.now, 300, 0, false); got != tc.winner || why != tc.reason {
				t.Fatalf("got %q/%q, want %q/%q", got, why, tc.winner, tc.reason)
			}
		})
	}
}

// TestP1TurnRotateNeverHoldsAConcurrentJob: the 2026-12-06 lockup. A budget-
// fitting job with no conversation (the Persona-A QC shape: its prompt charges the
// runtime's default_route_context, 256K, inside the 768K budget) must NOT
// rotate over a waiting coder conversation when the entry carries spare
// concurrency and KV budget room beside the live occupants — it runs in
// parallel, so the rotation must not hold it behind anyone's turn. A job the
// capacity proof bars (no room beside the occupants) still contends normally.
func TestP1TurnRotateNeverHoldsAConcurrentJob(t *testing.T) {
	t.Parallel()
	// The live shape: the coder conversation A's turn is RUNNING (end=0, still
	// generating), and a Persona-A QC job (no conversation, budget-fitting) queues
	// behind it. The entry has spare concurrency and KV budget room beside the
	// live occupant.
	taken := p1Turn{owner: "A", start: 100, end: 0, tool: true}
	coder := p1Candidate{job: "coder-followup", owner: "A", runtime: "model-q4", queued: 115}
	personaA := p1Candidate{job: "persona-a-qc", owner: "", runtime: "model-q4", queued: 105}

	// The concurrent Persona-A job never wins the rotation over the running
	// coder's queued follow-up: it runs in parallel, so nobody waits for it.
	rows := []p1Candidate{personaA, coder}
	rows[0].concurrent = true
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 120, 300, 0, false); got != "coder-followup" || why != "continue" {
		t.Fatalf("concurrent persona-a = %q/%q, want the coder's own follow-up (the persona-a job runs in parallel)", got, why)
	}
	// With the entry at capacity (no concurrent proof) the personaA job contends
	// normally: the running coder's conversation keeps its window (end=0, no
	// tool gap measured yet) and the personaA job waits for it.
	rows[0].concurrent = false
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 120, 300, 0, false); got != "coder-followup" || why != "continue" {
		t.Fatalf("contending persona-a = %q/%q, want the coder's follow-up (the genuine contention case keeps its rule)", got, why)
	}
	// After the coder's turn ends with a tool follow-up, the tool gap stands:
	// the contending personaA job waits the gap (the rotation is not exclusive
	// only when the capacity proof says so). The coder's own follow-up queued
	// INSIDE the gap keeps the turn (the follow-up rule); the personaA job does
	// not — it waits the gap out.
	taken.end = 110
	coder.queued = 125 // queued inside the 20 s tool gap (end 110 + 20)
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 120, 300, 0, false); got != "coder-followup" || why != "continue" {
		t.Fatalf("gap window coder = %q/%q, want the coder's own follow-up inside its gap", got, why)
	}
	coder.queued = 105 // the coder's follow-up is NOT queued inside the gap
	// The protected coder conversation keeps its entry for its own queued work
	// (the follow-up rule: `continue`), so a contending personaA job waits behind
	// the conversation, never the gap — and when the coder's own work drains,
	// the personaA job rotates in.
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 120, 300, 0, false); got != "coder-followup" || why != "continue" {
		t.Fatalf("gap window = %q/%q, want the coder's own queued follow-up to keep the entry (a contending persona-a job never takes it from under a live conversation)", got, why)
	}
	// With the coder's own work gone, the rotation serves the oldest contending
	// job — and only once the tool gap has lapsed; inside it the personaA job
	// waits (the gap is the conversation's, not the rotation's).
	rows = rows[:1]
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 120, 300, 0, false); got != "" || why != "tool_gap" {
		t.Fatalf("gap window alone = %q/%q, want the tool gap to stand for a contending persona-a job", got, why)
	}
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 135, 300, 0, false); got != "persona-a-qc" || why != "rotate" {
		t.Fatalf("expired gap = %q/%q, want persona-a-qc (the genuine contention case is unchanged)", got, why)
	}
	// The concurrent personaA job still runs in parallel after the gap: the
	// rotation never holds it, even when the coder conversation is protected.
	rows[0].concurrent = true
	if got, why := chooseP1(rows, taken, entryP1{}, "model-q4", 135, 300, 0, false); got != "" || why != "empty" {
		t.Fatalf("concurrent after gap = %q/%q, want empty: the only candidate runs in parallel, so the rotation never holds it behind a drained conversation", got, why)
	}
}

func TestP1DispatchOnIdleEntryWithLoadTelemetry(t *testing.T) {
	t.Parallel()
	q, seam, _ := capacityCanaryHarness(t)
	q.order.p1 = newP1Turns(true)
	q.order.profiles = &fakeProfiles{loaded: "model-chat"}
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam.busy[entry], seam.load[entry] = false, 0

	warm := admitSess(t, q, "warm", "model-chat", "warm", 4)
	coder := admitSess(t, q, "coder", "model-coding", "coder", 1)
	if id, out := dispatchLoad(t, q, seam); id != coder || out != OfferAccepted {
		t.Fatalf("dispatch = (%q, %v), want P1 %q ahead of warm P4 %q", id, out, coder, warm)
	}
	if got := status(t, q, warm); got != StatusQueued {
		t.Fatalf("warm P4 status = %v, want queued", got)
	}
}

func TestP1DispatchJoinsBusyEntryWithSpareCapacity(t *testing.T) {
	t.Parallel()
	q, seam, _ := capacityCanaryHarness(t)
	q.order.p1 = newP1Turns(true)
	q.order.profiles = &fakeProfiles{loaded: "model-coding"}
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	active := admitSess(t, q, "active", "model-coding", "active", 1)
	if _, err := q.markRunning(active, entry); err != nil {
		t.Fatal(err)
	}
	seam.occupant[entry] = active

	cold := admitSess(t, q, "cold", "model-render", "cold", 1)
	parallel := admitSess(t, q, "parallel", "model-coding", "parallel", 1)
	if id, out := dispatchLoad(t, q, seam); id != parallel || out != OfferAccepted {
		t.Fatalf("dispatch = (%q, %v), want parallel P1 %q", id, out, parallel)
	}
	if got := status(t, q, cold); got != StatusQueued {
		t.Fatalf("different-runtime P1 status = %v, want queued", got)
	}
	seam.load[entry] = 2
	admitSess(t, q, "third", "model-coding", "third", 1)
	if id, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch accepted %q at capacity", id)
	}
}

func TestP1TurnProtectsLoadedRuntimeOnTheFallbackEntry(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.q.order.p1 = newP1Turns(true)
	f.card.loaded["GPU-A"], f.card.loaded["GPU-B"] = "rt.a", "rt.c"
	f.card.busy["GPU-A"] = true
	f.admit("cold", "mind", 1, "A")
	f.clk.Advance(25 * time.Second)
	f.admit("warm-1", "solo.c", 1, "B")
	f.run("warm-1", "GPU-B")
	f.clk.Advance(275 * time.Second)
	f.admit("warm-2", "solo.c", 1, "B")
	f.run("cold", "GPU-B")
}

func TestP1TurnLetsAJobUseAnotherEntryDuringToolGap(t *testing.T) {
	t.Parallel()
	q, seam, _ := gapHarness(t, defaultBandWaits)
	q.order.p1 = newP1Turns(true)
	a := admitSess(t, q, "a", "model-coding", "A", 1)
	if got := run(t, q, seam); got != a {
		t.Fatalf("got %q, want A", got)
	}
	endTurn(t, q, seam, a, "GPU-A")
	b := admitSess(t, q, "b", "model-chat", "B", 1)
	if got := run(t, q, seam); got != b || lastEntry(t, seam) != "GPU-B" {
		t.Fatalf("got %q, want B on GPU-B", got)
	}
}

func TestP1TurnRetainsStartWhenFollowupQueuedInsideGraceButAcceptedLater(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		tool      bool
		arrival   float64
		wantStart float64
	}{
		{"tool followup", true, 199, 100},
		{"ordinary followup", false, 186, 100},
		{"outside ordinary grace", false, 188, 205},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			turns := newP1Turns(true)
			j := Job{JobID: "first", SessionID: "A", Priority: 1, ExecutedEntry: "GPU-A", QueuedAt: 99}
			turns.accept(j, 100, "model-q", 0)
			j.Status, j.ToolFollowup = StatusDone, tc.tool
			turns.end(j, 180)
			j.JobID, j.QueuedAt = "followup", tc.arrival
			turns.accept(j, 205, "model-q", 0)
			if turn, _ := turns.snapshot(j.ExecutedEntry, "", 205); turn.start != tc.wantStart {
				t.Fatalf("turn start = %g, want %g (enqueue within grace must survive offer delay)", turn.start, tc.wantStart)
			}
		})
	}
}

func TestP1TurnGraceStartsAtEndOfLongInference(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		tool  bool
		grace time.Duration
	}{
		{"tool", true, 20 * time.Second},
		{"ordinary", false, 7 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q, seam, clk := gapHarness(t, defaultBandWaits)
			q.order.p1 = newP1Turns(true)
			a := admitSess(t, q, "a", "model-coding", "A", 1)
			if got := run(t, q, seam); got != a {
				t.Fatalf("first = %q, want A", got)
			}
			clk.Advance(90 * time.Second)
			b := admitSess(t, q, "b", "model-coding", "B", 1)
			if tc.tool {
				endTurn(t, q, seam, a, "GPU-A")
			} else {
				if _, err := q.CompleteWith(a, map[string]any{"ok": true}, false, "model-coding"); err != nil {
					t.Fatal(err)
				}
				seam.busy["GPU-A"] = false
			}
			clk.Advance(tc.grace - time.Second)
			if got := run(t, q, seam); got != "" {
				t.Fatalf("P1 rotated early to %q; inference start is not the anchor", got)
			}
			clk.Advance(time.Second)
			if got := run(t, q, seam); got != b {
				t.Fatalf("grace expired: got %q, want waiting B", got)
			}
		})
	}
}

// A card can free after planning, while a parallel pump returns an earlier
// offer. Only contenders ranked by this pass can use the newly free card.
func TestP1WalkWaitsForAPlanOnANewlyFreeCard(t *testing.T) {
	t.Parallel()
	q, _, clk := gapHarness(t, defaultBandWaits)
	q.order.p1 = newP1Turns(true)
	id := admitSess(t, q, "replan", "model-coding", "next-session", 1)
	job, err := q.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	rows := []Job{*job}
	now := float64(clk.Now().Unix())
	free := false
	eligible := func(Job, string) bool { return free }
	gate := q.order.newEntryGate(rows, now, eligible, nil)
	gate.planP1(rows, eligible)
	free = true
	if !gate.deferred(*job, "GPU-A") {
		t.Fatal("the walk allowed a P1 job absent from this card's plan")
	}

	next := q.order.newEntryGate(rows, now, eligible, nil)
	next.planP1(rows, eligible)
	if next.deferred(*job, "GPU-A") {
		t.Fatalf("the next plan failed to select the waiting job: %v", next.why)
	}
}
