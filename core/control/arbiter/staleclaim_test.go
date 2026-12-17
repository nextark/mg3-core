package arbiter

import "testing"

// TestStaleClaimNeverFences is the 2026-10-30 claims-leak class pin
// (INV-arbiter-11): the durable waiting claim expires under the
// refusal-freshness window and "no longer blocks admission". The fencing
// reads (strongerDemand, the deferred-restore anchors) passed fresh=0, so
// crash-era claims of DEAD jobs fenced every acquire forever — live: both
// cards sat in acquiring->idle loops with 28 queued jobs and idle GPUs.
// Contrast: a fresh claim still fences (the waitlist IS the turn queue).
func TestStaleClaimNeverFences(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	window := a.claimFresh(fixtureCard)
	if window <= 0 {
		t.Fatal("the fixture card must configure the refusal-freshness window (INV-arbiter-11)")
	}

	// A crash-era claim: waited long past the freshness window.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:dead-job", OwnerID: "dead", ClientID: "dead", JobID: "gone",
		Priority:  1,
		CreatedAt: clk.now().Add(-2 * window),
		WaitStart: clk.now().Add(-2 * window),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	if _, ok := a.strongerDemand(fixtureCard, "holder", 3, clk.now()); ok {
		t.Fatal("a claim past the refusal-freshness window must never fence (INV-arbiter-11)")
	}

	// A live waiter: fresh claim, same priority, still fences.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:live-waiter", OwnerID: "waiter", ClientID: "waiter", JobID: "job",
		Priority:  1,
		CreatedAt: clk.now(),
		WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	if _, ok := a.strongerDemand(fixtureCard, "holder", 3, clk.now()); !ok {
		t.Fatal("a fresh claim must keep fencing (the GPU turn queue — never FIFO)")
	}
}
