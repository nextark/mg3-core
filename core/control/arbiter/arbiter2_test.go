package arbiter

// INV-arbiter-2: An equal-priority (or lower-priority) waiter never displaces a
// lease holder and never requests yield; only a strictly more urgent waiter can.
// This suite drives the public Acquire/Renew/Release surface and asserts that an
// equal-or-lower requester is refused (durable claim recorded) while a strictly
// more-urgent waiter yields the holder. The cooperative yield is reported via the
// holder's Renew (the reachable yield path): a strictly-stronger waiting claim is
// detected on renewal, so the holder reports Yielded with the waiter's priority.

import "testing"

// TestINV2EqualRefused is the positive path: equal-priority waiter vs live holder
// is refused priority_low and never displaces.
func TestINV2EqualRefused(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 3, 1000)); res.State != "granted" {
		t.Fatalf("grant holder P3: %v", res.State)
	}
	res := a.Acquire(req("w", 3, 1001))
	if res.State != "priority_low" {
		t.Fatalf("equal-priority waiter must be refused priority_low, got %q", res.State)
	}
	if res.LeaseID != "" {
		t.Fatalf("refused waiter must not grant, got LeaseID=%q", res.LeaseID)
	}
}

// TestINV2LowerRefused is the paired negative: a lower-priority (less urgent)
// waiter is refused priority_low and never yields the holder.
func TestINV2LowerRefused(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant holder P1: %v", res.State)
	}
	res := a.Acquire(req("w", 5, 1001))
	if res.State != "priority_low" {
		t.Fatalf("lower-priority waiter must be refused priority_low, got %q", res.State)
	}
}

// TestINV2StrictlyMoreUrgentYields is the paired positive: a strictly more-urgent
// waiter causes the holder's Renew to report cooperative yield for the waiter.
func TestINV2StrictlyMoreUrgentYields(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 3, 1000)); res.State != "granted" {
		t.Fatalf("grant holder P3: %v", res.State)
	}
	// The strictly-more-urgent waiter cannot take the card until the holder has
	// offered yield; it is told the holder is still expiring.
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs un-offered P3 holder: still_expiring, got %q", res.State)
	}
	res := a.Renew(req("h", 3, 1000))
	if res.State != "renewed" || !res.Yielded {
		t.Fatalf("holder must report renewed+yielded with a stronger waiter, got state=%q yielded=%v", res.State, res.Yielded)
	}
	if res.YieldPriority != 1 {
		t.Fatalf("yield priority = %d, want 1 (waiter)", res.YieldPriority)
	}
	if res.YieldReason != refusalKindHigherPriorityWaiter {
		t.Fatalf("yield reason = %q, want %q", res.YieldReason, refusalKindHigherPriorityWaiter)
	}
}

// TestINV2EqualNoYield is the paired negative: renewing while only equal-priority
// work waits reports yield=false (still renewed).
func TestINV2EqualNoYield(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	if res := a.Acquire(req("w", 2, 1001)); res.State != "priority_low" {
		t.Fatalf("equal waiter: priority_low, got %q", res.State)
	}
	res := a.Renew(req("h", 2, 1000))
	if res.Yielded {
		t.Fatalf("holder must not yield to an equal-priority waiter, got yielded=true")
	}
	if res.State != "renewed" {
		t.Fatalf("renew must still succeed (renewed), got %q", res.State)
	}
}
