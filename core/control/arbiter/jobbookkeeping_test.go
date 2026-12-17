package arbiter

// CO-66b: the arbiter's boundary bookkeeping. A renewal that goes on to a new
// job records it, so that job's heartbeats are heartbeats (rule 1: a running
// job is never interrupted) and its own turn starts there; a renewal answered
// with a yield does not record its job. The flip cool-off busy is a wait like
// any refusal: the requester's claim stands across its hints.

import (
	"testing"
	"time"
)

func TestASecondJobOnALeaseIsABoundaryOnceAndHasItsOwnTurn(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	ext := req("persona-a", 1, 1001)
	ext.Unit = ""
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external acquire = %q, want granted", got.State)
	}
	clk.advance(250 * time.Second)
	job2 := ext
	job2.JobID = "job-persona-a-2"
	if got := a.Renew(job2); got.State != "renewed" || got.Yielded {
		t.Fatalf("the second job's first renewal with nothing waiting = %+v, want renewed", got)
	}
	demand := func() {
		c := queueClaim("async-v1-waiter")
		c.CreatedAt, c.WaitStart = a.now(), a.now()
		if err := a.store.insertClaim(fixtureCard, c); err != nil {
			t.Fatalf("insert claim: %v", err)
		}
	}
	// 150 s into the second job (400 s into the lease): a heartbeat.
	clk.advance(150 * time.Second)
	demand()
	if got := a.Renew(job2); got.Yielded {
		t.Fatalf("a heartbeat of the job the lease runs yielded: %+v", got)
	}
	if row, _, _ := a.store.ownerState("persona-a"); row.yielded {
		t.Fatal("a heartbeat marked the running holder yielded")
	}
	// 310 s into the second job: past its own turn.
	clk.advance(160 * time.Second)
	demand()
	if got := a.Renew(job2); !got.Yielded || got.YieldReason != "turn_bound_exceeded" {
		t.Fatalf("310 s into the second job = %+v, want yielded turn_bound_exceeded", got)
	}
}

func TestARenewalAnsweredWithAYieldDoesNotRecordItsJob(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	ext := req("persona-a", 1, 1001)
	ext.Unit = ""
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external acquire = %q, want granted", got.State)
	}
	c := queueClaim("async-v1-waiter")
	c.CreatedAt, c.WaitStart = a.now(), a.now()
	if err := a.store.insertClaim(fixtureCard, c); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	job2 := ext
	job2.JobID = "job-persona-a-2"
	if got := a.Renew(job2); !got.Yielded {
		t.Fatalf("the boundary under an owed equal claim = %+v, want yielded", got)
	}
	if row, _, _ := a.store.ownerState("persona-a"); row.jobID != ext.JobID {
		t.Fatalf("the row's job = %q after a yielded boundary, want %q (the holder was told to stop there)", row.jobID, ext.JobID)
	}
}

func TestAClientThatObeysTheFlipCooloffHintKeepsItsClaim(t *testing.T) {
	t.Parallel()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	fresh := a.claimFresh(fixtureCard)
	card, _ := a.reg.Card(fixtureCard)
	// The resident's own P1 work keeps its model hot.
	hot := func() { a.noteResidentActivity(fixtureCard, card.ResidentModelKey(), "", 1, clk.now()) }
	hot()
	waiter := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	standing := func() (waitClaim, bool) {
		claims, err := a.store.waitClaimsView(fixtureCard, clk.now(), fresh)
		if err != nil {
			t.Fatalf("read claims: %v", err)
		}
		for _, c := range claims {
			if c.OwnerID == waiter.Owner && !c.Withdrawn {
				return c, true
			}
		}
		return waitClaim{}, false
	}
	res := a.Acquire(waiter)
	if res.State != "busy" || res.Grant != nil || res.RetryAfter <= 0 {
		t.Fatalf("inside the cool-off = %q grant=%+v hint=%v, want busy with no stop", res.State, res.Grant, res.RetryAfter)
	}
	first, ok := standing()
	if !ok {
		t.Fatal("the cool-off busy left no claim")
	}
	for waited := time.Duration(0); waited < 3*fresh; waited += res.RetryAfter {
		if res.RetryAfter >= fresh {
			t.Fatalf("the hint %v sends the requester past its claim's life %v", res.RetryAfter, fresh)
		}
		clk.advance(res.RetryAfter)
		hot()
		c, ok := standing()
		if !ok {
			t.Fatalf("%v into the wait the claim was gone when the requester came back on the hint", waited+res.RetryAfter)
		}
		if !c.CreatedAt.Equal(first.CreatedAt) {
			t.Fatalf("the claim's arrival moved from %v to %v", first.CreatedAt, c.CreatedAt)
		}
		if res = a.Acquire(waiter); res.State != "busy" || res.Grant != nil {
			t.Fatalf("the requester's next ask inside the cool-off = %q grant=%+v", res.State, res.Grant)
		}
	}
}
