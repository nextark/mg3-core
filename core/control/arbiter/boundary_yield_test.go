package arbiter

// THE BOUNDARY YIELD (operator 2026-11-01): "persona-a doesnt get grace against
// same prio… it finishes job and yields to same prio; But coder keeps grace."
// An EXTERNAL (unit-less) holder's renewal naming a NEW job is its job
// boundary: same-priority waiting work takes the card there, and the holder
// is marked yielded so the acquire routes past it. A same-job renewal is a
// mid-job heartbeat and never yields (INV-arbiter-2 holds for the running
// job). A MANAGED holder keeps its grace against same-priority demand.
//
// The demand in these tests is the QUEUE'S CLAIM (the live shape: the dispatch
// leaves wait_claims on the card while the offer gate nacks upstream) — never
// an acquire, so the boundary rule is the only thing that can yield.

import (
	"testing"
	"time"
)

func queueClaim(job string) waitClaim {
	return waitClaim{
		ClaimID: "c:queue:" + job, OwnerID: "queue:card:" + job, ClientID: "queue:card:" + job,
		JobID: job, Unit: "card-a-q6", Priority: 1,
	}
}

func TestExternalHolderYieldsAtJobBoundaryToSamePrioWaiter(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)

	ext := req("persona-a", 1, 1001)
	ext.Unit = "" // an EXTERNAL (unit-less) holder — the personaA class
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external holder acquire = %q, want granted", got.State)
	}
	c := queueClaim("async-v1-waiter")
	c.CreatedAt, c.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// MID-JOB heartbeat (same job id): no yield — the current job finishes.
	hb := req("persona-a", 1, 1001)
	hb.Unit = ""
	if got := a.Renew(hb); got.Yielded {
		t.Fatalf("a same-job renewal is a heartbeat and must not yield: %+v", got)
	}

	// THE BOUNDARY (new job id): the external yields to the same-prio waiter.
	boundary := req("persona-a", 1, 1001)
	boundary.Unit = ""
	boundary.JobID = "job-persona-a-2"
	got := a.Renew(boundary)
	if !got.Yielded {
		t.Fatalf("an external job boundary under same-prio waiting work must yield: %+v", got)
	}
	if got.YieldReason != "same_priority_waiter" {
		t.Fatalf("yield reason = %q, want same_priority_waiter", got.YieldReason)
	}

	// The yield is ENFORCED, not advised: the holder is marked yielded so
	// the next acquire routes work past it (grant.go's released||yielded).
	row, ok, err := a.store.ownerState("persona-a")
	if err != nil || !ok {
		t.Fatalf("holder row missing after the boundary yield: ok=%v err=%v", ok, err)
	}
	if !row.yielded {
		t.Fatal("the yielded mark must land on the external holder's row at the boundary")
	}
}

func TestManagedHolderKeepsGraceAtEqualPrio(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)

	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	c := queueClaim("async-v1-ext-waiter")
	c.Unit, c.OwnerID, c.ClientID = "", "persona-a-2", "persona-a-2"
	c.CreatedAt, c.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// The managed holder's own NEW-job renewal keeps its grace at equal
	// priority ("But coder keeps grace").
	boundary := req("coder", 1, 1000)
	boundary.JobID = "job-coder-2"
	if got := a.Renew(boundary); got.Yielded {
		t.Fatalf("a managed holder must keep its grace against same-prio demand: %+v", got)
	}
}

func TestExternalTurnBoundYieldsToSamePrioWaiter(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	ext := req("persona-a", 1, 1001)
	ext.Unit = ""
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external holder acquire = %q, want granted", got.State)
	}
	c := queueClaim("async-v1-turn-bound")
	c.CreatedAt, c.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// WITHIN the turn bound: the same-job renewal is a heartbeat (the
	// workflow's current turn finishes first).
	clk.advance(60 * time.Second)
	hb := req("persona-a", 1, 1001)
	hb.Unit = ""
	if got := a.Renew(hb); got.Yielded {
		t.Fatalf("within the turn bound a same-job renewal must not yield: %+v", got)
	}

	// PAST the turn bound: the workflow has ridden one job id across turns —
	// the renewal is at its boundary and yields to the waiting same-prio work.
	clk.advance(time.Duration(extTurnBoundSecs) * time.Second)
	c2 := queueClaim("async-v1-turn-bound-2")
	c2.CreatedAt, c2.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c2); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	got := a.Renew(hb)
	if !got.Yielded || got.YieldReason != "turn_bound_exceeded" {
		t.Fatalf("past the turn bound the same-job renewal must yield (turn_bound_exceeded): %+v", got)
	}
}
