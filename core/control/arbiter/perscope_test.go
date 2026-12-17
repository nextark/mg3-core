package arbiter

import (
	"testing"
	"time"
)

// Per-resource grant-gate scope (the 2026-10-30 "both GPUs idle" defect).
//
// The refusal class `lower_priority_waiter` (refusalKindPriorityLow) is a port
// invention; the reference mg3 arbiter never emits it. On a physically-free
// card it refuses only for a strictly-stronger SAME-CARD waiter
// (admission.stronger_waiter_refusal), never for equal work. A RELEASED row is
// a deferred-restore anchor (INV-arbiter-5), not a live competitor: it must not
// pin the card and refuse fresh equal-priority work while the GPU sits idle.

// TestFreeCardWithReleasedRowGrants is the failing scenario: R1 is busy with a
// waiter/demand, R2 is physically free but carries a RELEASED row from a prior
// job at the same priority. A fresh priority-1 request on R2 must GRANT, not
// return priority_low / lower_priority_waiter. Before the fix the released row
// was treated as an active holder and the request was refused priority_low.
func TestFreeCardWithReleasedRowGrants(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 40000

	// R1 (fixtureCard) busy, plus a waiter/demand on R1.
	if res := a.Acquire(req("chat", 1, 1000)); res.State != "granted" {
		t.Fatalf("chat R1 = %q, want granted", res.State)
	}
	// A lower-priority waiter on R1 is refused and records the durable demand.
	a.Acquire(reqOn(fixtureCard, "w1", 5, 1001))

	// R2 (thirdCard): a prior job ran at priority 1 then released. The card is
	// physically free; its released row must not bar fresh equal-priority work.
	if res := a.Acquire(reqOn(thirdCard, "prev", 1, 1002)); res.State != "granted" {
		t.Fatalf("prev R2 = %q, want granted", res.State)
	}
	rel := a.Release(Request{Card: thirdCard, Owner: "prev", JobID: "job-prev"})
	if rel.State != "released" {
		t.Fatalf("prev release = %q, want released", rel.State)
	}

	res := a.Acquire(reqOn(thirdCard, "render", 1, 1001))
	if res.State != "granted" {
		t.Fatalf("free R2 with a released row must grant, got %q (refusal %+v)", res.State, res.Refusal)
	}
}

// TestCrossCardWaiterDoesNotBlockFreeCard is the cross-card contrast: a
// waiter/demand (and a holder) on busy R1 must never suppress a grant on free
// R2. Lease decisions are scoped per resource.
func TestCrossCardWaiterDoesNotBlockFreeCard(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 40000

	if res := a.Acquire(req("chat", 1, 1000)); res.State != "granted" {
		t.Fatalf("chat R1 = %q, want granted", res.State)
	}
	// High-priority waiter on R1 (refused -> durable same-card demand).
	a.Acquire(reqOn(fixtureCard, "w1", 1, 1001))

	// R2 (thirdCard) is completely free. A priority-1 request must grant
	// regardless of R1's holder and waiter.
	res := a.Acquire(reqOn(thirdCard, "render", 1, 1002))
	if res.State != "granted" {
		t.Fatalf("free R2 must grant despite R1 holder+waiter, got %q (refusal %+v)", res.State, res.Refusal)
	}
}

// TestActiveHolderStillQueuesByPriority is the negative/contrast: genuine
// same-card contention (an ACTIVE holder) must still queue by priority. An
// equal-or-lower request waits (priority_low); a strictly-more-urgent request is
// favored (it takes the yield path, never priority_low).
func TestActiveHolderStillQueuesByPriority(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 40000

	// An ACTIVE holder on R2 at priority 5.
	if res := a.Acquire(reqOn(thirdCard, "lo", 5, 1001)); res.State != "granted" {
		t.Fatalf("lo R2 = %q, want granted", res.State)
	}

	// Equal-priority request is genuinely queued behind the active holder.
	res := a.Acquire(reqOn(thirdCard, "eq", 5, 1002))
	if res.State != "priority_low" {
		t.Fatalf("equal-priority request behind an active holder = %q, want priority_low", res.State)
	}

	// Strictly-more-urgent request is favored: it takes the cooperative-yield
	// path (the holder yields at its bounded step; the request grants on its
	// immediate retry). Operator invariant 2026-10-30: a weaker holder's
	// expired window must never starve stronger queued work — the previous
	// "still_expiring forever" behavior is exactly the P3-blocks-P1 inversion.
	hi := a.Acquire(reqOn(thirdCard, "hi", 1, 1002))
	if hi.State != "yielded" {
		t.Fatalf("higher-priority request against an active holder = %q, want yielded (the yield path)", hi.State)
	}
}

// TestReleasedRowZeroFlipHoldGrantsStronger is the F1 regression test: a
// strictly-more-urgent request must NOT starve behind a released row that has no
// flip-hold (the common deferred-release shape). The released holder is a
// deferred-restore anchor, not a priority competitor, so the more-urgent work
// takes the card instead of being refused until the row's TTL expires while
// weaker work is granted (priority inversion).
func TestReleasedRowZeroFlipHoldGrantsStronger(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 40000
	// R2 carries a released row (zero flip-hold) from a prior priority-2 job.
	if res := a.Acquire(reqOn(thirdCard, "prev", 2, 1002)); res.State != "granted" {
		t.Fatalf("prev R2 = %q, want granted", res.State)
	}
	a.Release(Request{Card: thirdCard, Owner: "prev", JobID: "job-prev"})
	// A strictly-more-urgent request must be granted, not starved.
	res := a.Acquire(reqOn(thirdCard, "strong", 1, 1001))
	if res.State != "granted" {
		t.Fatalf("a released row with no flip-hold must not starve a more-urgent request, got %q", res.State)
	}
}

// TestReleasedRowYieldsToStrongerSameCardWaiter is the F2 regression test
// (reference rule 2: "a weaker holder must never re-grab the card between a
// release and the stronger job's acquisition"): a weaker request must not
// re-grab the card past a released row while a strictly-stronger same-card
// waiter/demand is queued. The weaker request is deferred; the stronger one is
// granted on retry.
func TestReleasedRowYieldsToStrongerSameCardWaiter(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 40000
	// stron holds R1 so its demand is backed by a live lease.
	if res := a.Acquire(req("stron", 1, 1000)); res.State != "granted" {
		t.Fatalf("stron R1 = %q, want granted", res.State)
	}
	// R2 carries a released row (zero flip-hold).
	a.Acquire(reqOn(thirdCard, "prev", 1, 1002))
	a.Release(Request{Card: thirdCard, Owner: "prev", JobID: "job-prev"})
	// stron publishes a priority-1 demand on R2 (a strictly-stronger same-card waiter).
	a.RecordDemand(Request{Card: thirdCard, Owner: "stron", OwnerPID: 1000, JobID: "job-stron-b", Priority: 1})
	// A weaker request must NOT re-grab past the released row (the stronger
	// waiter fences it).
	if res := a.Acquire(reqOn(thirdCard, "weak", 5, 1001)); res.State == "granted" {
		t.Fatalf("a weaker request must not re-grab past a released row while a stronger waiter is queued, got %q", res.State)
	}
	// The stronger request is granted on retry.
	if res := a.Acquire(reqOn(thirdCard, "stron-b", 1, 1002)); res.State != "granted" {
		t.Fatalf("the stronger request must be granted past the released row, got %q", res.State)
	}
}

// TestReleasedRowOpenFlipHoldPreservesAntiFlap — the F4(c) pin is SUPERSEDED
// by operator ruling 2026-10-30 ("no GPU idle while work is queued"): an open
// flip-hold must NEVER bar a strictly-more-urgent request on a free card (the
// verified starvation: P1 renders behind idle holds). The hold defers the
// restore; the stronger request takes the card (granted or the cooperative
// yield — no lease change until the holder's bounded step ends).
func TestReleasedRowOpenFlipHoldPreservesAntiFlap(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second) // open flip-hold
	res := a.Acquire(req("w", 1, 1002))
	if res.State != "granted" && !(res.State == "yielded" && res.Yielded) {
		t.Fatalf("an open flip-hold must not bar a strictly-more-urgent request, got %q", res.State)
	}
}
