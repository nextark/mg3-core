package arbiter

// INV-arbiter-3: Yield is cooperative and strictly-stronger-only, requested at the
// current job's completion boundary, with no debounce; a running generation is
// never killed to satisfy it. The cooperative yield is reported via the holder's
// Renew (the reachable path): the holder keeps its lease and reports Yielded with
// the strictly-stronger waiter's priority, and its lease is never reaped/killed
// merely for having a stronger waiter. This suite asserts the cooperative,
// strictly-stronger-only, non-killable shape.

import "testing"

// Test3CooperativeYieldKeepsLease is the positive path: a strictly-stronger
// waiter makes the holder's Renew report yield=true, but the holder's lease is
// preserved (renewed) — yield never kills a running generation.
func Test3CooperativeYieldKeepsLease(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 3, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	// Stronger waiter waits.
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs P3 holder: still_expiring, got %q", res.State)
	}
	res := a.Renew(req("h", 3, 1000))
	if res.State != "renewed" || !res.Yielded {
		t.Fatalf("holder must renew (lease preserved) and report yield, got state=%q yielded=%v", res.State, res.Yielded)
	}
	// Renew again: still renewed — the generation was never killed by the waiter.
	res2 := a.Renew(req("h", 3, 1000))
	if res2.State != "renewed" {
		t.Fatalf("holder generation must survive (renewed), got %q", res2.State)
	}
}

// Test3StrictlyStrongerOnly is the paired negative: an equal or lower-priority
// waiter never triggers yield.
func Test3StrictlyStrongerOnly(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	// Equal-priority waiter refused priority_low.
	if res := a.Acquire(req("w", 2, 1001)); res.State != "priority_low" {
		t.Fatalf("equal waiter: priority_low, got %q", res.State)
	}
	res := a.Renew(req("h", 2, 1000))
	if res.Yielded {
		t.Fatalf("holder must not yield to an equal-priority waiter, got yield=true")
	}
	if res.State != "renewed" {
		t.Fatalf("renew must still succeed, got %q", res.State)
	}
}

// Test3StrongerSameCardYields is the paired positive across the boundary: a
// strictly-stronger waiter on the SAME card triggers yield; the demand is
// card-local (INV-arbiter-10), which Test10CardLocalDemand checks elsewhere.
func Test3StrongerSameCardYields(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 3, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	// The stronger waiter on the fixture card refuses (records a durable claim).
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter: still_expiring, got %q", res.State)
	}
	res := a.Renew(req("h", 3, 1000))
	if res.State != "renewed" || !res.Yielded || res.YieldPriority != 1 {
		t.Fatalf("holder must yield to same-card P1 waiter, got state=%q yield=%v yprio=%d", res.State, res.Yielded, res.YieldPriority)
	}
}
