package arbiter

// A new job never starts past a standing stronger claim (operator 2026-11-11:
// "it should've finished whatever it had, yielded to the p1 (regardless persona-a
// or something else) and not started again until no p1s"). Live 2026-11-10 on
// the card-2: a P1 render's claim stood while Persona-m's P2 reviewer ran job after
// job, each one taking the card back between the yield it had just honored and
// the render's next poll.

import (
	"testing"
	"time"
)

const strongerExternal = "gpu-persona-a-0123456789ab"

// yieldedToAStrongerExternal runs a managed P2 job to the boundary it owes a
// P1 external claim: the claim arrives behind the running job, the holder's
// renewal reports the yield, the holder releases. The job is a CODER turn, so
// every refusal below is the rule with no grace exception.
func yieldedToAStrongerExternal(t *testing.T) (*Arbiter, *fakeClock, Request) {
	t.Helper()
	a, clk, _, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return true })
	if res := a.Acquire(req("slot", 2, 1000)); res.State != "granted" {
		t.Fatalf("the P2 job's acquire = %q, want granted", res.State)
	}
	ext := borrower(strongerExternal, 1, 1001)
	if res := a.Acquire(ext); res.State != refusalKindQueueBusy {
		t.Fatalf("the P1 external claim behind a running job = %q, want %q", res.State, refusalKindQueueBusy)
	}
	if r := a.Renew(req("slot", 2, 1000)); !r.Yielded || r.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("the holder's renewal must report the yield it owes the P1 claim, got %+v", r)
	}
	if r := a.Release(req("slot", 2, 1000)); r.State != "released" {
		t.Fatalf("the holder's boundary release = %q", r.State)
	}
	return a, clk, ext
}

func nextJob(owner string, prio, pid int) Request {
	r := req(owner, prio, pid)
	r.JobID = "job-" + owner + "-2"
	return r
}

func TestNewJobWaitsBehindAStrongerExternalClaim(t *testing.T) {
	t.Parallel()

	t.Run("refused while the claim stands, and nothing is stopped for it", func(t *testing.T) {
		t.Parallel()
		a, clk, _ := yieldedToAStrongerExternal(t)
		for _, wait := range []time.Duration{0, 60 * time.Second} {
			clk.advance(wait)
			res := a.Acquire(nextJob("slot", 2, 1000))
			if res.State != refusalKindHigherPriorityWaiter || res.Grant != nil {
				t.Fatalf("the next P2 job %v after the yield = %q grant=%+v, want %q and no decision record",
					wait, res.State, res.Grant, refusalKindHigherPriorityWaiter)
			}
		}
	})

	t.Run("the same job still resumes on its own row", func(t *testing.T) {
		t.Parallel()
		a, _, _ := yieldedToAStrongerExternal(t)
		if res := a.Acquire(req("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the same job's re-acquire = %q, want granted (the idempotent re-acquire)", res.State)
		}
	})

	t.Run("granted once the claim was granted and released", func(t *testing.T) {
		t.Parallel()
		a, clk, ext := yieldedToAStrongerExternal(t)
		if res := a.Acquire(ext); res.State != "busy" || res.Grant == nil {
			t.Fatalf("the external's turn = %q grant=%+v, want the flip (busy with the resident's stop)", res.State, res.Grant)
		}
		if res := a.Acquire(ext); res.State != "granted" {
			t.Fatalf("the external's retry on the emptied card = %q, want granted", res.State)
		}
		if res := a.Acquire(nextJob("slot", 2, 1000)); res.State == "granted" {
			t.Fatalf("the next P2 job took the card from the live P1 lease")
		}
		if r := a.Release(ext); r.State != "released" {
			t.Fatalf("the external's release = %q", r.State)
		}
		// The card's keep-warm carry holds a weaker request after the release
		// (operator 2026-12-14, the rank ruling). Advance past the carry window
		// so the test verifies the card is free for the next P2 job, not the carry.
		clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
		if res := a.Acquire(nextJob("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the next P2 job after the P1 work left = %q, want granted", res.State)
		}
	})

	t.Run("granted once the claim is withdrawn", func(t *testing.T) {
		t.Parallel()
		a, _, ext := yieldedToAStrongerExternal(t)
		if r := a.Release(ext); r.State != "released" {
			t.Fatalf("the external's cancel = %q, want released (the claim withdrawn)", r.State)
		}
		if res := a.Acquire(nextJob("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the next P2 job after the claim's withdrawal = %q, want granted", res.State)
		}
	})

	t.Run("granted once the claim lapses", func(t *testing.T) {
		t.Parallel()
		a, clk, _ := yieldedToAStrongerExternal(t)
		clk.advance(a.claimFresh(fixtureCard))
		if res := a.Acquire(nextJob("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the next P2 job after the claim's freshness window = %q, want granted", res.State)
		}
	})

	// The queue publishes a claim for every job it holds queued, the ones it
	// is holding back included (breaker, named model, canary). It orders its
	// own jobs; weighed here, one held P1 job would freeze every weaker job
	// on the cards of its chain.
	t.Run("the queue's own stronger claim does not bar its slot", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		if res := a.Acquire(req("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the P2 job's acquire = %q", res.State)
		}
		if r := a.Release(req("slot", 2, 1000)); r.State != "released" {
			t.Fatalf("the P2 job's release = %q", r.State)
		}
		if err := a.SignalQueueDemand(QueueDemand{
			Card: fixtureCard, Owner: "queue:" + fixtureCard, JobID: "job-held", Unit: "model-coding", Priority: 1,
		}); err != nil {
			t.Fatalf("signal the queue's held P1 job: %v", err)
		}
		if res := a.Acquire(nextJob("slot", 2, 1000)); res.State != "granted" {
			t.Fatalf("the slot's next P2 job behind the queue's own P1 claim = %q, want granted", res.State)
		}
	})

	t.Run("an equal claim keeps the coder's tie", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		a.SetCoderTurnReporter(func(string) bool { return true })
		if res := a.Acquire(req("slot", 1, 1000)); res.State != "granted" {
			t.Fatalf("the coder's acquire = %q", res.State)
		}
		if res := a.Acquire(borrower(strongerExternal, 1, 1001)); res.State != refusalKindQueueBusy {
			t.Fatalf("the equal external claim = %q, want %q", res.State, refusalKindQueueBusy)
		}
		if r := a.Release(req("slot", 1, 1000)); r.State != "released" {
			t.Fatalf("the coder's release = %q", r.State)
		}
		if res := a.Acquire(nextJob("slot", 1, 1000)); res.State != "granted" {
			t.Fatalf("the coder's next turn behind an EQUAL external claim = %q, want granted", res.State)
		}
	})
}

// TestRefusedNewJobNeverStopsTheResident replays 2026-11-10 04:52:14 on the
// card-2: the reviewer's excluded peer yielded to the P1 claim and released, the
// resident came back, and the reviewer's next P2 job flipped that resident out
// again before any bar looked at the claim. The bar now answers first.
func TestRefusedNewJobNeverStopsTheResident(t *testing.T) {
	t.Parallel()
	a, _, _ := newExcludedPeerArb(t)
	peerJob := func(job string) Request {
		r := req("slot", 2, 1000)
		r.Unit, r.JobID = excludedPeerKey, job
		return r
	}
	if res := a.Acquire(peerJob("review-1")); res.State != "granted" {
		t.Fatalf("the reviewer's first job = %q, want granted", res.State)
	}
	ext := borrower(strongerExternal, 1, 1001)
	if res := a.Acquire(ext); res.State == "granted" {
		t.Fatalf("the P1 external took a card the exclusion holds")
	}
	if r := a.Renew(peerJob("review-1")); !r.Yielded {
		t.Fatalf("the reviewer's renewal must report the yield it owes the P1 claim, got %+v", r)
	}
	if r := a.Release(peerJob("review-1")); r.State != "released" {
		t.Fatalf("the reviewer's boundary release = %q", r.State)
	}
	a.armResident(fixtureCard) // the resident is back up between the two jobs

	res := a.Acquire(peerJob("review-2"))
	if res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the reviewer's next job with the P1 claim standing = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	if res.Grant != nil {
		t.Fatalf("a refused job shipped a decision record (the resident's stop): %+v", res.Grant)
	}
	if !a.residentArmed(fixtureCard) {
		t.Fatalf("a refused job disarmed the resident: its flip ran before the bar")
	}
	// The card is the P1 claim's: its own flip takes the resident out.
	if res := a.Acquire(ext); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the P1 external's turn = %q grant=%+v, want the flip", res.State, res.Grant)
	}
}

// TestFlipEmptiedCardStaysWithItsOwner replays 2026-11-10 04:47:53: the P1
// render's FIRST contact with the card was the flip (the resident's stop
// shipped, the slot's row was cleared), and five seconds later a P2 job with
// no row of its own took the emptied card, ending the flip. The flip's answer
// now leaves the render's claim standing, and a flip in flight exempts its
// owner only.
func TestFlipEmptiedCardStaysWithItsOwner(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000 // the resident holds the card below the floor

	ext := borrower(strongerExternal, 1, 1001)
	if res := a.Acquire(ext); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the P1 external's first contact = %q grant=%+v, want the flip", res.State, res.Grant)
	}
	vr.free[fixtureCard] = 31000 // the teardown landed

	if res := a.Acquire(req("slot", 2, 1000)); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P2 job on the card emptied for the P1 flip = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	res := a.Acquire(ext)
	if res.State != "granted" {
		t.Fatalf("the flip owner's retry = %q, want granted", res.State)
	}
	if len(res.StoppedUnits) != 1 || res.StoppedUnits[0] != "model-coding" {
		t.Fatalf("the flip's grant lost its stopped_units (the refused job consumed the flip): %v", res.StoppedUnits)
	}
}
