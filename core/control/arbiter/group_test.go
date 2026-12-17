package arbiter

// Inside a band the card stays with the batch it is running (group.go).
// Operator 2026-11-11: "STILL NO FIFO - always group the loaded model of same
// prio"; "We NEVER wanna have FIFO causing ABABABAB queue processing ... The
// only exception would be coder ... coder p1 can interrupt a batch".

import (
	"testing"
	"time"
)

const (
	externalRender1 = "gpu-persona-a-aaaaaaaaaaaa" // the batch's running lease
	externalRender2 = "gpu-persona-a-bbbbbbbbbbbb" // the same client's next job
	otherClient   = "gpu-persona-c-cccccccccccc"   // another external client
)

// onlyCoder wires a coder-turn reporter that knows exactly one job as a turn.
func onlyCoder(a *Arbiter, turn string) {
	a.SetCoderTurnReporter(func(job string) bool { return job == turn })
}

// queued publishes the queue's claim for one waiting job (queuedemand.go).
func queued(t *testing.T, a *Arbiter, job string, prio int) {
	t.Helper()
	if err := a.SignalQueueDemand(QueueDemand{
		Card: fixtureCard, Owner: "queue:" + fixtureCard, JobID: job, Unit: "model-coding", Priority: prio,
	}); err != nil {
		t.Fatalf("signal the queue's claim for %s: %v", job, err)
	}
}

func holding(t *testing.T, a *Arbiter, owner string, prio int) Request {
	t.Helper()
	r := borrower(owner, prio, 1001)
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("the external batch's first lease = %q, want granted", res.State)
	}
	return r
}

func boundaryOf(r Request, job string) Request {
	r.JobID = job
	return r
}

// takes acquires for r and returns the final state, riding the one flip step
// an unnamed borrower may meet first (busy with the resident's stop, then the
// retry on the emptied card).
func takes(a *Arbiter, r Request) string {
	res := a.Acquire(r)
	if res.State == "busy" && res.Grant != nil {
		res = a.Acquire(r)
	}
	return res.State
}

func TestExternalBatchKeepsTheCardAgainstEqualQueueWork(t *testing.T) {
	t.Parallel()
	// W(1) above the turn bound: the equal claim's wait below stays inside
	// its band's window (at W(1) it is owed the card, TestStarvationBoundEndsTheBatch).
	a, clk := newArbWithBandWaits(t, [5]int{2 * extTurnBoundSecs, 900, 1800, 3600, 7200})
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 1)
	queued(t, a, "tag-1", 1) // equal priority, not a coder turn

	if r := a.Renew(boundaryOf(ext, "render-2")); r.Yielded {
		t.Fatalf("the batch's job boundary yielded to equal work that is not a coder turn: %+v", r)
	}
	if row, _, _ := a.store.ownerState(externalRender1); row.yielded {
		t.Fatalf("the holder's row was marked yielded for equal work that is not a coder turn")
	}
	// One job id ridden past the turn bound is a boundary too, under the same rule.
	clk.advance(time.Duration(extTurnBoundSecs+1) * time.Second)
	queued(t, a, "tag-1", 1) // the queue keeps its claim fresh
	if r := a.Renew(ext); r.Yielded {
		t.Fatalf("past the turn bound the batch yielded to equal work that is not a coder turn: %+v", r)
	}

	// A coder turn is the exception: it takes the card when the current job ends.
	queued(t, a, "turn-1", 1)
	r := a.Renew(boundaryOf(ext, "render-3"))
	if !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the batch's boundary with a coder turn waiting = %+v, want the same_priority_waiter yield", r)
	}
	if row, _, _ := a.store.ownerState(externalRender1); !row.yielded {
		t.Fatalf("the yield to the coder turn must be marked on the holder's row")
	}
}

func TestStrongerWorkStillCutsTheBatch(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 2)
	queued(t, a, "tag-1", 1) // stronger, and not a coder turn
	if r := a.Renew(ext); !r.Yielded || r.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("a batch's renewal with stronger work waiting = %+v, want the higher_priority_waiter yield", r)
	}
}

// TestStarvationBoundEndsTheBatch: the one clock that bounds a batch is the
// claim's band window W(band) (the scheduling law's starvation bound until
// 2026-11-25, docs/QUEUE_PLAN.md R2), counted from the claim's original
// arrival. A claim that went quiet past the freshness window lost that
// arrival: its next assertion starts a new wait.
func TestStarvationBoundEndsTheBatch(t *testing.T) {
	t.Parallel()
	const bound = 600
	a, clk := newArbWithBandWaits(t, uniformWaits(bound))
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 1)
	queued(t, a, "tag-1", 1)
	keepAlive := func(d time.Duration) { // the queue refreshes; the holder heartbeats
		for end := clk.now().Add(d); clk.now().Before(end); {
			clk.advance(60 * time.Second)
			queued(t, a, "tag-1", 1)
			if r := a.Renew(ext); r.State != "renewed" {
				t.Fatalf("heartbeat = %q", r.State)
			}
		}
	}
	keepAlive((bound - 60) * time.Second)
	if r := a.Renew(boundaryOf(ext, "render-2")); r.Yielded {
		t.Fatalf("%d s into the wait (bound %d) the batch yielded to equal queue work: %+v", bound-60, bound, r)
	}
	keepAlive(60 * time.Second)
	r := a.Renew(boundaryOf(ext, "render-3"))
	if !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("past the starvation bound the batch's boundary = %+v, want the same_priority_waiter yield", r)
	}

	// The same wait with the claim gone quiet for a freshness window.
	b, clkB := newArbWithBandWaits(t, uniformWaits(bound))
	onlyCoder(b, "turn-1")
	extB := holding(t, b, externalRender1, 1)
	queued(t, b, "tag-1", 1)
	for i := 0; i < bound/60+2; i++ {
		clkB.advance(60 * time.Second)
		b.Renew(extB)
		if i != 4 && i != 5 { // two refreshes missed: 180 s of silence, fresh window 120 s
			queued(t, b, "tag-1", 1)
		}
	}
	if r := b.Renew(boundaryOf(extB, "render-2")); r.Yielded {
		t.Fatalf("a claim that went quiet kept its starvation credit: %+v", r)
	}
}

// TestCoderTurnTakesTheCardAtTheBatchBoundary: the coder's P1 turn gets the
// card when the external holder's current job ends, even with the batch's next
// job already claiming, and keeps it against that claim. Until 2026-11-11 the
// batch's next request took the card back over the released row.
func TestCoderTurnTakesTheCardAtTheBatchBoundary(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 1)
	next := borrower(externalRender2, 1, 1001)
	next.JobID = "render-2"
	if res := a.Acquire(next); res.State == "granted" {
		t.Fatalf("the batch's next job took a card its own client holds")
	}
	turn := req("slot", 1, 1000)
	turn.JobID = "turn-1"
	if res := a.Acquire(turn); res.State != "yielded" {
		t.Fatalf("the coder turn behind a running render = %q, want the cooperative yield", res.State)
	}

	r := a.Renew(boundaryOf(ext, "render-1b"))
	if !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the batch's boundary with a coder turn waiting = %+v, want the yield", r)
	}
	if rel := a.Release(ext); rel.State != "released" {
		t.Fatalf("the batch's boundary release = %q", rel.State)
	}
	if res := a.Acquire(next); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the batch's next job with the coder turn waiting = %q, want %q (coder wins the tie)", res.State, refusalKindHigherPriorityWaiter)
	}
	if res := a.Acquire(turn); res.State != "granted" {
		t.Fatalf("the coder turn at the batch's boundary = %q, want granted", res.State)
	}
}

// TestEqualQueueWorkWaitsForTheBatch is the other direction: an equal job that
// is not a coder turn does not get the card at the boundary, and not between
// two jobs of the batch either.
func TestEqualQueueWorkWaitsForTheBatch(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 1)
	next := borrower(externalRender2, 1, 1001)
	next.JobID = "render-2"
	if res := a.Acquire(next); res.State == "granted" {
		t.Fatalf("the batch's next job took a card its own client holds")
	}
	tag := req("slot", 1, 1000)
	tag.JobID = "tag-1"
	if res := a.Acquire(tag); res.State == "granted" {
		t.Fatalf("an equal queue job took a running render's card")
	}

	if r := a.Renew(boundaryOf(ext, "render-1b")); r.Yielded {
		t.Fatalf("the batch's boundary yielded to an equal job that is not a coder turn: %+v", r)
	}
	// The lease went on to render-1b (CO-66b: the renewal records it), so
	// that is the job its release names.
	if rel := a.Release(boundaryOf(ext, "render-1b")); rel.State != "released" {
		t.Fatalf("the batch's release = %q", rel.State)
	}
	if res := a.Acquire(tag); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("an equal queue job between two jobs of the batch = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	if state := takes(a, next); state != "granted" {
		t.Fatalf("the batch's next job = %q, want granted", state)
	}
	if res := a.Acquire(tag); res.State == "granted" {
		t.Fatalf("an equal queue job took the batch's running render's card")
	}
	// The batch is over once nothing of it stands: the queue job runs.
	if rel := a.Release(next); rel.State != "released" {
		t.Fatalf("the batch's last release = %q", rel.State)
	}
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("the equal queue job after the batch = %q, want granted", res.State)
	}
}

// TestStarvedQueueJobPassesTheBatch: between two jobs of the batch, a queue
// job past the starvation bound takes the card.
func TestStarvedQueueJobPassesTheBatch(t *testing.T) {
	t.Parallel()
	const bound = 300
	a, clk := newArbWithBandWaits(t, uniformWaits(bound))
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 1)
	queued(t, a, "tag-1", 1)
	next := borrower(externalRender2, 1, 1001)
	next.JobID = "render-2"
	tag := req("slot", 1, 1000)
	tag.JobID = "tag-1"
	for waited := 0; waited < bound; waited += 60 {
		clk.advance(60 * time.Second)
		queued(t, a, "tag-1", 1)
		a.Renew(ext)
		a.Acquire(next) // the batch keeps its next claim fresh
	}
	if rel := a.Release(ext); rel.State != "released" {
		t.Fatalf("the batch's release = %q", rel.State)
	}
	// The credit is the job's own: a job that just arrived still waits for
	// the batch, however long another job has waited.
	fresh := req("slot", 1, 1000)
	fresh.JobID = "tag-2"
	if res := a.Acquire(fresh); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a queue job that just arrived, beside a starved one = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("a queue job past the starvation bound, between two jobs of the batch = %q, want granted", res.State)
	}
}

// TestOwnRequestersClaimsNeverYieldItsHolder: a requester's claim for its next
// job is its batch. It arms nothing against the lease that requester holds; it
// counts against everyone else.
func TestOwnRequestersClaimsNeverYieldItsHolder(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	ext := holding(t, a, externalRender1, 2)
	own := borrower(externalRender2, 1, 1001) // the same client's next job, even at a stronger priority
	own.JobID = "render-2"
	if res := a.Acquire(own); res.State == "granted" {
		t.Fatalf("the client's next job took the card its own lease holds")
	}

	for _, r := range []Request{ext, boundaryOf(ext, "render-1b")} {
		if got := a.Renew(r); got.Yielded {
			t.Fatalf("a holder was told to yield to its own requester's claim (job %s): %+v", r.JobID, got)
		}
	}
	clk.advance(time.Duration(extTurnBoundSecs+1) * time.Second)
	a.Acquire(own) // still claiming
	if got := a.Renew(ext); got.Yielded {
		t.Fatalf("past the turn bound a holder was told to yield to its own requester's claim: %+v", got)
	}
	if row, _, _ := a.store.ownerState(externalRender1); row.yielded {
		t.Fatalf("the holder's row was marked yielded for its own requester's claim")
	}

	// Another client's stronger claim is a competitor: today's rule, unchanged.
	stranger := borrower(otherClient, 1, 1001)
	if res := a.Acquire(stranger); res.State == "granted" {
		t.Fatalf("another client took a held card")
	}
	if got := a.Renew(ext); !got.Yielded || got.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("a holder with ANOTHER client's stronger claim waiting = %+v, want the higher_priority_waiter yield", got)
	}

	// And the batch's claim counts against everyone else: with the lease
	// released, a weaker job of the queue does not take the card past it.
	if rel := a.Release(ext); rel.State != "released" {
		t.Fatalf("release = %q", rel.State)
	}
	if rel := a.Release(stranger); rel.State != "released" {
		t.Fatalf("the other client's cancel = %q", rel.State)
	}
	if res := a.Acquire(req("slot", 2, 1000)); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P2 queue job past the batch's standing P1 claim = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
}

// TestExternalOnItsOwnRowIsWeighedLikeAnyRequest: the queue orders its own
// jobs, so a slot's next job on its own row is not weighed against the queue's
// claims. An external requester has no such order with the queue: its next job
// on its own row meets the same bar as on a free card.
func TestExternalOnItsOwnRowIsWeighedLikeAnyRequest(t *testing.T) {
	t.Parallel()

	t.Run("an equal coder turn wins the tie", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		onlyCoder(a, "turn-1")
		ext := holding(t, a, externalRender1, 1)
		if rel := a.Release(ext); rel.State != "released" {
			t.Fatalf("release = %q", rel.State)
		}
		queued(t, a, "turn-1", 1)
		if res := a.Acquire(boundaryOf(ext, "render-2")); res.State != refusalKindHigherPriorityWaiter || res.Grant != nil {
			t.Fatalf("an external's next job on its own row with a coder turn waiting = %q grant=%+v, want %q and no stop",
				res.State, res.Grant, refusalKindHigherPriorityWaiter)
		}
	})

	t.Run("a stronger queue job is not passed", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		onlyCoder(a, "turn-1")
		ext := holding(t, a, externalRender1, 2)
		if rel := a.Release(ext); rel.State != "released" {
			t.Fatalf("release = %q", rel.State)
		}
		queued(t, a, "tag-1", 1) // stronger, not a coder turn
		if res := a.Acquire(boundaryOf(ext, "render-2")); res.State != refusalKindHigherPriorityWaiter {
			t.Fatalf("an external's next P2 job on its own row past a P1 queue job = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
		}
	})
}

// TestFlipOwnerCompletesItsTurnOverAgainstEqualClaims: the card was emptied
// for the flip's owner; an equal claim that arrives while the resident drains
// does not take the turn-over from it (a stronger one does: newjobbar_test.go).
func TestFlipOwnerCompletesItsTurnOverAgainstEqualClaims(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	ext := borrower(externalRender1, 1, 1001)
	if res := a.Acquire(ext); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the external's first contact = %q, want the flip", res.State)
	}
	vr.free[fixtureCard] = 31000
	queued(t, a, "turn-1", 1) // an equal coder turn arrives during the drain
	res := a.Acquire(ext)
	if res.State != "granted" || len(res.StoppedUnits) != 1 {
		t.Fatalf("the flip owner's retry with an equal claim arrived meanwhile = %q stopped=%v, want its grant", res.State, res.StoppedUnits)
	}
}

func TestRequesterOfReadsTheReservationMint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{externalRender1, externalRender2, true},
		{externalRender1, otherClient, false},
		{"gpu-persona-a-worker-aaaaaaaaaaaa", "gpu-persona-a-worker-bbbbbbbbbbbb", true},
		{"gpu-persona-a-worker-aaaaaaaaaaaa", externalRender1, false},
		{"2835c0dd-bcec-4d5c-9060-ded82282c1e0", "2835c0dd-bcec-4d5c-9060-ded82282c1e0", true},
		{"2835c0dd-bcec-4d5c-9060-ded82282c1e0", "398d486c-a4b8-42a3-9bed-10925e9f79a0", false},
		{"queue:card-1", "2835c0dd-bcec-4d5c-9060-ded82282c1e0", false},
		{"gpu-persona-a-notamint", "gpu-persona-a-alsonotone", false}, // not the mint: each its own requester
	} {
		if got := sameRequester(tc.a, tc.b); got != tc.same {
			t.Errorf("sameRequester(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}
