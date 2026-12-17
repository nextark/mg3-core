package arbiter

import (
	"testing"
	"time"
)

// TestExternalHoldLivesOnlyWhileTheGPUBusy is the 2026-10-31 operator ruling pin
// ("for persona-a we don't use a grace period") — the original's _abandoned legacy
// branch (mg3.bak arbiter.py:525-556, gpu_blocking_procs): an
// EXTERNAL/unit-less holder's activity is REAL GPU WORK PROCESSES, never a
// renewal or a named (often finished) job id. A dark card advances the
// 420s abandoned-idle countdown and the hold is reaped; a working GPU keeps
// the hold however long the render runs. Live incident: personaA's window holds
// renewed with stale job ids and reserved the card-1 indefinitely while the GPU
// sat dark, starving every queued coder job.
func TestExternalHoldLivesOnlyWhileTheGPUBusy(t *testing.T) {
	// (a) dark card: the hold dies at the bound DESPITE fresh renewals.
	a, clk, _, _, _ := newArb(t, false)
	a.SetBlockingProcsProbe(func(card string) (int, error) { return 0, nil })
	seedExternalHolder(t, a, clk, "gpu-persona-a-win", 30*time.Minute)

	// The first idle observation anchors the countdown (never reap blind).
	r := req("gpu-persona-a-win", 3, 1000)
	r.Unit = "" // external: unit-less, exactly like the window holds
	clk.advance(200 * time.Second)
	if res := a.Renew(r); res.State != "renewed" {
		t.Fatalf("renew = %q, want renewed (the hold is live until the idle bound)", res.State)
	}
	_ = a.ReapSweep()
	if rows, _ := a.store.holdersOnCard(fixtureCard); len(rows) != 1 {
		t.Fatal("the hold was reaped on its FIRST idle observation — the countdown must anchor")
	}

	// Past the bound: the renewal is NOT activity (personaA's stale-job renewals)
	// and the dark card reaps the hold — despite the fresh heartbeat and the
	// live owner PID that used to keep it alive forever.
	clk.advance(defaultAbandonedIdleSecs + time.Second)
	_ = a.Renew(r) // the renew consult classifies it abandoned
	_ = a.ReapSweep()
	if rows, _ := a.store.holdersOnCard(fixtureCard); len(rows) != 0 {
		t.Fatal("a dark-card external hold survived past the abandoned-idle bound — 'no grace period for persona-a' (the original's legacy branch)")
	}

	// (b) working GPU: the hold lives however long the render runs.
	a2, clk2, _, _, _ := newArb(t, false)
	a2.SetBlockingProcsProbe(func(card string) (int, error) { return 3, nil })
	seedExternalHolder(t, a2, clk2, "gpu-persona-a-render", 30*defaultAbandonedIdleSecs) // TTL outlives the idle advance
	clk2.advance(20 * defaultAbandonedIdleSecs)
	_ = a2.ReapSweep()
	if rows, _ := a2.store.holdersOnCard(fixtureCard); len(rows) != 1 {
		t.Fatal("a holder whose GPU is ACTIVELY WORKING was reaped — real GPU work is the activity truth")
	}

	// (c) managed runtime holders keep the claim-backed rules (the original's
	// mg3-q6/q4 branch): a job-backed renewal is activity even though the
	// backend llama process is exempt from the work-proc count.
	a3, clk3, _, _, _ := newArb(t, false)
	a3.SetBlockingProcsProbe(func(card string) (int, error) { return 0, nil })
	seedStaleHolder(t, a3, clk3, "managed", time.Minute, 30*time.Minute, 999)
	clk3.advance(2 * defaultAbandonedIdleSecs)
	if res := a3.Renew(req("managed", 3, 1000)); res.State != "renewed" {
		t.Fatalf("renew = %q, want renewed", res.State)
	}
	_ = a3.ReapSweep()
	if rows, _ := a3.store.holdersOnCard(fixtureCard); len(rows) != 1 {
		t.Fatal("a managed holder with observed backed work must not be reaped (claim-backed activity)")
	}
}

// seedExternalHolder seeds a LIVE external/unit-less holder (personaA's
// window-hold class): fresh heartbeat, live owner PID, no unit.
func seedExternalHolder(t *testing.T, a *Arbiter, clk *fakeClock, id string, ttl time.Duration) {
	t.Helper()
	h := &holder{
		id: id, role: "", priority: 1, card: fixtureCard,
		phase:             LeasePhaseActive,
		jobID:             "",
		start:             clk.now().Add(-time.Minute),
		expiry:            clk.now().Add(ttl),
		lastHB:            clk.now(),
		claimedPID:        1000,
		claimedStartTicks: 999,
		livePID:           1000,
		liveStartTicks:    999,
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

// TestOwnLiveLeaseReacquireIsIdempotent ports the original's rule verbatim
// (mg3.bak arbiter.py:822-824: "idempotent re-acquire of one's own live
// lease" -> state "held", reused:True): a requester presenting its own LIVE
// lease re-acquires it whether the row is active or released. Live incident
// 2026-10-31: the actor's missed release at a restart left an ACTIVE own row;
// every acquire for the next job was refused as "waiting demand" while the
// bounce refreshed the ghost's heartbeat — the actor self-exiled from its own
// card until the row was manually deleted. A THIRD party behind the live row
// is unchanged (still fenced — INV-arbiter-2).
func TestOwnLiveLeaseReacquireIsIdempotent(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	// The actor's own ACTIVE row (a missed release at a restart).
	seedStaleHolder(t, a, clk, "actor-own", time.Minute, 30*time.Minute, 999)

	// The actor re-acquires for its NEXT job: resumed, never self-refused.
	r := req("actor-own", 3, 1000)
	r.JobID = "job-next"
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("own-lease re-acquire = %q, want granted (the original's reused:True)", res.State)
	}

	// A third party behind the same live row is still fenced.
	if res := a.Acquire(req("other", 3, 1001)); res.State == "granted" {
		t.Fatalf("a third party must not take a live holder's card, got %q", res.State)
	}
}

// TestCoderP1BeatsExternalP1ButTheRenderFinishes ports the operator's retired
// turn-taking rule (2026-10-31): "Coder P1 vs Persona-A P1 — coder always wins,
// but it still lets the current persona-a job finish." A managed runtime
// requester at EQUAL priority takes the cooperative-yield path against an
// external holder: the render completes at its job boundary and the card
// changes hands — never a mid-render kill, never a permanent fence. A WEAKER
// coder request still does not displace a hotter holder (INV-arbiter-2).
func TestCoderP1BeatsExternalP1ButTheRenderFinishes(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedExternalHolder(t, a, clk, "gpu-persona-a-render", 30*time.Minute)

	// Coder P1 against personaA P1: the yield path (the coder wins the queue;
	// the current render finishes first).
	coder := req("actor-1", 1, 1000)
	if res := a.Acquire(coder); res.State != "yielded" {
		t.Fatalf("coder P1 vs persona-a P1 = %q, want yielded (the render finishes, then the coder)", res.State)
	}

	// A weaker coder request never displaces the hotter holder.
	if res := a.Acquire(req("actor-2", 3, 1001)); res.State != refusalKindPriorityLow {
		t.Fatalf("coder P3 vs persona-a P1 = %q, want %q", res.State, refusalKindPriorityLow)
	}
}

// TestCoderWinsTheHandoffOverExternalAtEqualP1 is the operator's 2026-10-31
// policy pin ("Coder P1 vs Persona-A P1 — coder always wins, but it still lets
// the current persona-a job finish"), the retired system's
// stronger_waiter_refusal ("Release does not erase its claim, so a fast
// weaker actor cannot steal the handoff") plus the managed tie-break: a
// personaA (external/unit-less) acquire never takes a FREE card over a managed
// runtime's equal-or-stronger waiting claim. The managed requester is never
// blocked by an external claim of equal priority.
func TestCoderWinsTheHandoffOverExternalAtEqualP1(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	// The coder's P1 waiting claim (its acquire was refused while a render ran).
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:actor-1:job-coder", OwnerID: "actor-1", ClientID: "actor-1",
		JobID: "job-coder", Unit: "model-coding", Priority: 1,
		CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// personaA's fast re-acquire at P1 must NOT steal the handoff.
	personaA := req("gpu-persona-a-x", 1, 1000)
	personaA.Unit = ""
	if res := a.Acquire(personaA); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("persona-a P1 vs the coder's P1 claim = %q, want %q (coder always wins the handoff)", res.State, refusalKindHigherPriorityWaiter)
	}

	// The coder's own acquire takes the card.
	if res := a.Acquire(req("actor-1", 1, 1001)); res.State != "granted" {
		t.Fatalf("coder P1 acquire = %q, want granted", res.State)
	}
}
