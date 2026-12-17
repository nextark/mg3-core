package arbiter

// INV-arbiter-7: An unknown or unbacked authority fences new admission; the
// arbiter never guesses an owner or card it cannot reconstruct. Unknown card
// (no registry entry) fences Acquire/Renew/Release with no_card; a request from
// an owner that never held a lease is owner_unproven (Renew) or not_ready
// (Release). A brand-new owner on a genuinely empty card still grants outright
// (that is INV-arbiter-7's positive: no incumbent to reconstruct against).
//
// Reachability: the unknown-card and never-held-owner fences are the first
// guards in Acquire/Renew/Release and run before any reconstruction, so every
// bucket below is observable through the public surface. The fenced result
// (INV-arbiter-8) needs a live grant first so the card is loadable, then the
// holder's identity goes unproven and its drain stays unproven (nil probe): the
// fence is the admission refusal for a lease whose slot cannot be drained.

import "testing"

// TestINV7UnknownCardFencesAcquire is the positive: an unknown card fences a
// fresh admission with no_card and never guesses it (INV-arbiter-7).
func TestINV7UnknownCardFencesAcquire(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Acquire(reqOn("GPU-NOPE", "x", 1, 1000))
	if res.State != refusalKindNoCard {
		t.Fatalf("unknown card must fence Acquire with no_card, got %q", res.State)
	}
}

// TestINV7UnknownCardFencesRenew is the paired positive: an unknown card also
// fences a renewal with no_card (INV-arbiter-7).
func TestINV7UnknownCardFencesRenew(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Renew(reqOn("GPU-NOPE", "x", 1, 1000))
	if res.State != refusalKindNoCard {
		t.Fatalf("unknown card must fence Renew with no_card, got %q", res.State)
	}
}

// TestINV7UnknownCardFencesRelease is the paired positive: an unknown card also
// fences a release with no_card (INV-arbiter-7).
func TestINV7UnknownCardFencesRelease(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Release(reqOn("GPU-NOPE", "x", 1, 1000))
	if res.State != refusalKindNoCard {
		t.Fatalf("unknown card must fence Release with no_card, got %q", res.State)
	}
}

// TestINV7RenewNeverHolderFences is the paired negative: renewing an owner that
// never held a lease is owner_unproven — the arbiter never renews a lease it
// cannot reconstruct (INV-arbiter-7).
func TestINV7RenewNeverHolderFences(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Renew(req("ghost", 1, 1000))
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("renew of a never-holder must be owner_unproven, got %q", res.State)
	}
}

// TestINV7ReleaseNeverHolderFences is the paired negative: releasing an owner
// that never held a lease is not_ready — there is nothing recorded to release
// (INV-arbiter-7).
func TestINV7ReleaseNeverHolderFences(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Release(req("ghost2", 1, 1000))
	if res.State != refusalKindNotReady {
		t.Fatalf("release of a never-holder must be not_ready, got %q", res.State)
	}
}

// TestINV7FreshOwnerGrantsEmptyCard is the positive: a brand-new owner on a
// genuinely empty card grants outright (INV-arbiter-7's admission of a
// reconstructible owner with no incumbent).
func TestINV7FreshOwnerGrantsEmptyCard(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Acquire(req("fresh", 2, 1000))
	if res.State != "granted" || res.LeaseID != "fresh" {
		t.Fatalf("fresh owner on empty card must grant with LeaseID=fresh, got state=%q lease=%q", res.State, res.LeaseID)
	}
}

// TestINV7DeadUnprovenDrainFences is the paired negative for the fenced path: a
// holder whose recorded identity goes unproven this cycle and whose drain stays
// unproven (nil vram probe) fences fresh admission — the slot is not freed for a
// more-urgent waiter (INV-arbiter-7/8). The initial live grant must load the
// card first, so the probe is only unproven once the holder is dead.
func TestINV7DeadUnprovenDrainFences(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	// Load the card with a live holder (probe readable).
	if res := a.Acquire(req("dead", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial live grant must succeed, got %q", res.State)
	}
	// Now the holder's identity is unproven (PID gone) and the drain cannot be
	// taken (nil probe): the slot must fence, not free.
	a.vram = nil
	liv.markGone(1000)
	if res := a.Acquire(req("new", 1, 1002)); res.State != refusalKindFenced {
		t.Fatalf("dead holder with unproven drain must fence admission, got %q", res.State)
	}
}
