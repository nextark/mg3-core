package arbiter

import (
	"testing"
	"time"
)

// TestQueueDemandBarsAWeakerSteal is the signal_demand port's end-to-end pin
// at the arbiter (admission.py:25-31: "Release does not erase its claim, so a
// fast weaker actor cannot steal the handoff"): the QUEUE's renewable waiting
// claim alone bars a weaker steal of the free card — no acquire attempt by the
// waiting job is needed (the live failure class: an entry that busy-acks
// before acquiring never becomes demand and the fence never forms).
func TestQueueDemandBarsAWeakerSteal(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)

	// The queue signals the coder P1's demand (the original's signal_demand).
	if err := a.SignalQueueDemand(QueueDemand{
		Card: fixtureCard, Owner: "queue:e1", JobID: "job-coder",
		Unit: "card-a-q6", Priority: 1,
	}); err != nil {
		t.Fatalf("signal: %v", err)
	}

	// A weaker EXTERNAL (unit-less — personaA's shape) steal is refused the
	// handoff.
	ext := req("persona-a-p2", 2, 1002)
	ext.Unit = ""
	if res := a.Acquire(ext); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a weaker external steal must be refused over the queue's claim, got %q", res.State)
	}
	// The operator's tie-break (2026-10-31): an equal-priority EXTERNAL steal
	// is refused too — the handoff is the managed lane's ("Coder P1 vs Persona-A
	// P1 — coder always wins").
	ext = req("persona-a-p1", 1, 1002)
	ext.Unit = ""
	if res := a.Acquire(ext); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("an equal external steal must be refused over the managed claim, got %q", res.State)
	}
	// The managed lane itself is never barred by its own demand.
	r := req("coder", 1, 1002)
	r.Unit = "card-a-q6"
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("the managed P1 must take the card, got %q", res.State)
	}

	// The withdrawn signal stops being demand (waiters.without): its job
	// stopped waiting.
	if err := a.SignalQueueDemand(QueueDemand{
		Card: fixtureCard, Owner: "queue:e1", JobID: "job-two", Unit: "card-a-q6", Priority: 1,
	}); err != nil {
		t.Fatalf("signal 2: %v", err)
	}
	if err := a.WithdrawQueueDemand(fixtureCard, "job-two"); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	// The card is held by "coder" now — a withdrawal changes nothing about a
	// live lease, but the claim must be GONE from the fence reads.
	claims, _ := a.store.waitClaimsView(fixtureCard, a.now(), a.claimFresh(fixtureCard))
	for _, c := range claims {
		if c.JobID == "job-two" {
			t.Fatalf("withdrawn demand must vanish from the fence reads: %+v", c)
		}
	}
}

// TestAJobThatStopsWaitingWithdrawsEveryClaimForIt is CO-66c (2026-11-13: Persona-m's
// job cancelled queued at 13:21:18 kept its claim until it lapsed at 13:26:15).
// A slot's refused acquire leaves a claim under its lease beside the queue's
// own; when the job stops waiting both go, another job's claim stays, and the
// card is free to work the cancelled job no longer outranks.
func TestAJobThatStopsWaitingWithdrawsEveryClaimForIt(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 1, 1000)); res.State != "granted" {
		t.Fatalf("holder grant = %q", res.State)
	}
	review := req("slot", 2, 1001)
	review.JobID = "review"
	if res := a.Acquire(review); res.State == "granted" {
		t.Fatalf("the review must wait behind the P1 holder, got %q", res.State)
	}
	other := req("slot", 3, 1001)
	other.JobID = "other"
	_ = a.Acquire(other)
	if err := a.SignalQueueDemand(QueueDemand{Card: fixtureCard, Owner: "queue:e1", JobID: "review", Unit: "model-coding", Priority: 2}); err != nil {
		t.Fatalf("signal: %v", err)
	}
	standing := func(job string) int {
		t.Helper()
		claims, err := a.store.waitClaimsView(fixtureCard, a.now(), a.claimFresh(fixtureCard))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range claims {
			if c.JobID == job && !c.Withdrawn {
				n++
			}
		}
		return n
	}
	if standing("review") != 2 || standing("other") != 1 {
		t.Fatalf("before: review %d claims, other %d; want the queue's and the slot's, and one", standing("review"), standing("other"))
	}

	if err := a.WithdrawQueueDemand(fixtureCard, "review"); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if standing("review") != 0 || standing("other") != 1 {
		t.Fatalf("after: review %d claims, other %d; want none, and the other job's kept", standing("review"), standing("other"))
	}
	if res := a.Release(Request{Owner: "holder"}); res.State != "released" {
		t.Fatalf("holder release = %q", res.State)
	}
	// The release of a managed lease arms the flip cool-off's hot-model
	// evidence (release.go). This test is about claim withdrawal, not the
	// cool-off: let the window lapse so the strictly weaker P3 re-acquire is
	// weighed on the withdrawal alone (operator ruling 2026-12-06: a strictly
	// weaker warm-adopt waits out the cool-off — cooloff_work_test.go pins it).
	clk.advance(a.cardFlipCooloff(fixtureCard) + time.Second)
	if res := a.Acquire(other); res.State != "granted" {
		t.Fatalf("the P3 job behind a withdrawn P2 claim = %q, want granted", res.State)
	}
	if res := a.Release(Request{Owner: "slot"}); res.State != "released" {
		t.Fatalf("slot release = %q", res.State)
	}
	// A job that waits again is new demand: its next refused ask stands.
	if res := a.Acquire(req("holder", 1, 1000)); res.State != "granted" {
		t.Fatalf("holder re-grant = %q", res.State)
	}
	_ = a.Acquire(review)
	if standing("review") != 1 {
		t.Fatalf("a requeued job's ask must record a fresh claim, got %d", standing("review"))
	}
}
