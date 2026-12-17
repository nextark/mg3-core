package arbiter

// The flip-hold busy is a wait like any refusal (CO-60 remainder (b)). Until
// 2026-11-13 it recorded no claim and hinted the hold's whole remainder: both
// live cards carry flip_hold_secs 600 against refusal_fresh_secs 300, so a
// requester that obeyed it came back after any claim it had had lapsed, and
// nothing of it stood on the card while it waited.

import (
	"testing"
	"time"
)

func TestAClientThatObeysTheFlipHoldHintKeepsItsClaim(t *testing.T) {
	t.Parallel()
	a, clk := newArbWithBandWaits(t, r2BandWaits)
	vr := a.vram.(*fakeVram)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	fresh := a.claimFresh(fixtureCard)
	a.flips[fixtureCard] = &flipTracker{anchorTS: clk.now(), holdSecs: int(4 * fresh / time.Second)}
	// Same-card resident work that wins the tie waits (an equal claim past
	// the starvation bound), and keeps asking: the hold is the instructed
	// busy for as long as it does.
	resident := func() {
		if err := a.store.insertClaim(fixtureCard, waitClaim{
			ClaimID: "c:resident:job-1", OwnerID: "resident", ClientID: "resident",
			JobID: "job-1", Unit: "model-coding", Priority: 2, CreatedAt: clk.now().Add(-1800 * time.Second), WaitStart: clk.now(),
		}); err != nil {
			t.Fatalf("seed resident claim: %v", err)
		}
	}
	resident()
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
		t.Fatalf("inside the flip hold = %q grant=%+v hint=%v, want the instructed busy with no stop", res.State, res.Grant, res.RetryAfter)
	}
	first, ok := standing()
	if !ok {
		t.Fatal("the flip-hold busy left no claim")
	}
	for waited := time.Duration(0); waited < 3*fresh; waited += res.RetryAfter {
		if res.RetryAfter >= fresh {
			t.Fatalf("the hint %v sends the requester past its claim's life %v", res.RetryAfter, fresh)
		}
		clk.advance(res.RetryAfter)
		resident()
		c, ok := standing()
		if !ok {
			t.Fatalf("%v into the wait the claim was gone when the requester came back on the hint", waited+res.RetryAfter)
		}
		if !c.CreatedAt.Equal(first.CreatedAt) {
			t.Fatalf("the claim's arrival moved from %v to %v", first.CreatedAt, c.CreatedAt)
		}
		if res = a.Acquire(waiter); res.State != "busy" || res.Grant != nil {
			t.Fatalf("the requester's next ask inside the hold = %q grant=%+v", res.State, res.Grant)
		}
	}
}
