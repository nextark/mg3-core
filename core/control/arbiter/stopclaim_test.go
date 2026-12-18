package arbiter

// stopclaim_test.go — ROW L52 (the queue-fixes design note): a claim
// whose unit the arbiter itself stopped (`arbiter_stop`) is released AT that
// stop, not left to outlive the failed run until a dead-reap.
//
// THE DEFECT (the row's 9 `reap reason=dead` lines since 12-13): the arbiter
// stops a unit; the unit's job's run fails; the actor's standing (warm-park)
// lease is STILL LIVE and renewing, so the job-terminal seam (ReleaseJob) spares
// it under D5's law (a job finishing must never release a lease its actor still
// owns for the warm window) and a strictly-stronger waiter is refused for the
// full park/idle window. The card is grantable ONLY at the abandoned-idle
// dead-reap (420 s) — the claim outlives the stop it was made for.
//
// THE FIX (two halves, this file is the arbiter's):
//   - 2b (slot/boundary.go): a failed run whose failure carries the arbiter
//     stop's grant identity (L337's IncidentID) never parks — it releases at the
//     boundary. The actor ends the stopped unit's lease at its own boundary.
//   - 2c (release.go ReleaseJob + stoprecord.go): the arbiter records its OWN
//     stop of a unit; the job-terminal seam releases the stopped unit's lease at
//     its terminal WITHOUT D5's isDead guard, catching the row the boundary
//     release missed. A finished job whose unit the arbiter did NOT stop keeps
//     the isDead guard verbatim (D5: the plain failed run's warm-park lease
//     stands — releasejob_test.go).
//
// THE KEY IS THE ARBITER'S OWN STOP, never "unit inactive" or "run failed"
// alone: a plain failed run with no arbiter stop keeps its warm-park lease (the
// paired NEG below pins it). The store-read seam is the same one the repro used
// (a.store.ownerState("actor").row.released); the retry loop is the waiter's
// grant surface.
//
// Controlled clocks only (fakeClock, no wall-clock sleeps); hermetic in-memory
// store per test; t.Parallel() safe (every arbiter owns its own store).

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// stopClaimWaiterPace is the waiter's retry cadence across the park window:
// inside the card's refusal-freshness window (the regdir fixture's
// refusal_fresh_secs 120), so every retry refreshes its standing claim exactly
// like a live queue retry loop would (INV-arbiter-11).
const stopClaimWaiterPace = 20 * time.Second

// TestStopClaimReleasesAtArbiterStop is the FIXED property (ROW L52 part 2c): a
// claim whose unit the arbiter STOPPED is released at that stop — the stopped
// unit's standing lease ends at its job's terminal, its (client, job) claim
// withdraws, and a strictly-stronger waiter is GRANTED within one retry. The
// card is grantable AT the stop, never outlived to `reap reason=dead`.
//
// The defect this replaces (the RED-on-purpose repro it flips) pinned the
// opposite verdict: the failed run's lease outlived the run and held the waiter
// off for the full park window until the abandoned-idle dead-reap.
func TestStopClaimReleasesAtArbiterStop(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	lines := traced(a)

	// (a) The job takes the card on its owner's standing lease.
	actor := req("actor", 2, 1000)
	if res := a.Acquire(actor); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	// The warm-park shape: the turn's end parks the lease on empty-job renewals
	// (releasejob_test.go's parked standing lease).
	park := req("actor", 2, 1000)
	park.JobID = ""
	if res := a.Renew(park); res.State != "renewed" {
		t.Fatalf("park renew = %q, want renewed", res.State)
	}

	// (b) THE ARBITER'S OWN STOP of the unit (the mint sites record it; here the
	// test drives the same seam the flip/held-card/host-lock stops reach). The
	// stop's grant identity is the unit's stopped runtime.
	a.noteStoppedUnit(fixtureCard, "model-coding", "gpu-stop-claim", "job-actor", clk.now())

	// (c) The job's run FAILS: the queue's job-terminal seam fires. THE FIX: the
	// stopped unit's standing lease releases at the terminal (the isDead guard is
	// bypassed for a stopped unit) — not spared to the dead-reap.
	a.ReleaseJob("job-actor")

	row, ok, err := a.store.ownerState("actor")
	if err != nil || !ok {
		t.Fatalf("the stopped unit's lease must be released at the job terminal, ok=%v err=%v", ok, err)
	}
	if !row.released {
		t.Fatalf("the stopped unit's standing lease must release at the job terminal (ROW L52 2c), row=%+v", row)
	}

	// (d) The strictly-stronger waiter is GRANTED within one retry — the card is
	// grantable AT the stop, never refused-until-the-reap.
	waiter := req("waiter", 1, 1001)
	res := a.Acquire(waiter)
	if res.State != "granted" {
		t.Fatalf("waiter at the stop = %+v, want granted (the card frees at the stop, not at the dead-reap)", res)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart {
		t.Fatalf("waiter's grant = %+v, want a start on the freed card", res.Grant)
	}

	// (e) The hold ENDED at the stop (CO-9): the queue is told, so it re-offers
	// without waiting on a clock. The journal names the release and the re-grant.
	ended := false
	for _, l := range *lines {
		if strings.Contains(l, "event=release") && strings.Contains(l, "owner=actor") {
			ended = true
			break
		}
	}
	if !ended {
		t.Fatalf("the release must leave a journal line (the hold ended), journal:\n%s", strings.Join(*lines, "\n"))
	}

	// (f) NO abandoned dead-reap: the fix must not lean on the 420 s fence. The
	// card freed AT the stop, so the only reap the journal may carry is the
	// released-row re-grant (the waiter's grant reaping the released anchor) —
	// never an `abandoned=true` reap of the actor.
	for _, l := range *lines {
		if strings.Contains(l, "event=reap") && strings.Contains(l, "owner=actor") &&
			strings.Contains(l, "abandoned=true") {
			t.Fatalf("the fix must not lean on the abandoned-idle fence (the card frees at the stop), journal line:\n%s", l)
		}
	}
}

// TestStopClaimSparedWithoutAStop is the D5 negative that proves the fix keys on
// the ARBITER'S OWN STOP, never on "run failed" alone: a failed run whose unit
// the arbiter did NOT stop keeps its warm-park standing lease (D5's law;
// releasejob_test.go). The strictly-stronger waiter stays refused while the lease
// stands — the cooperative-yield answer INV-arbiter-3 owns — exactly as before.
func TestStopClaimSparedWithoutAStop(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)

	// The job takes the card on its owner's standing lease, then parks.
	actor := req("actor", 2, 1000)
	if res := a.Acquire(actor); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	park := req("actor", 2, 1000)
	park.JobID = ""
	if res := a.Renew(park); res.State != "renewed" {
		t.Fatalf("park renew = %q, want renewed", res.State)
	}

	// NO stop record. The job-terminal seam fires for the failed run.
	a.ReleaseJob("job-actor")

	// D5's law: the plain failed run's standing lease SURVIVES (the isDead guard
	// spares a live holder).
	row, ok, err := a.store.ownerState("actor")
	if err != nil || !ok {
		t.Fatalf("the plain failed run's lease must survive its job terminal (D5), ok=%v err=%v", ok, err)
	}
	if row.released {
		t.Fatalf("a plain failed run with no arbiter stop must NOT release the warm-park lease (D5), row=%+v", row)
	}

	// The strictly-stronger waiter is still refused (the cooperative yield
	// INV-arbiter-3 owns) — the card is NOT freed by a failed run alone.
	waiter := req("waiter", 1, 1001)
	res := a.Acquire(waiter)
	if res.State != "yielded" || !res.Yielded || res.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("waiter without a stop = %+v, want the cooperative yield (a plain failed run frees nothing)", res)
	}
}
