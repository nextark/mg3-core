package arbiter

// INV-arbiter-12: A model in the configured host-RAM exclusion class is an
// arbiter admission concern. Its admission serializes against card leases
// through a host lock that precedes every card lock; while the exclusion is
// blocked, admission is refused on ALL cards, and a card already rendering
// under the exclusion blocks a fresh exclusion admission. A strictly stronger
// fresh demand (verified P1) may request yield — renewal reports
// yield_reason=host_ram_priority — and the holder may interrupt P2-or-lower work
// only after positive quiescence. Absent the config entry the class does not
// exist.
//
// Reachability: the host lock is DERIVED state (hostlock.go) — held exactly
// while a live exclusion-class lease exists — and read by hostLockAcquire
// before every card decision (decision.go), so the blocked and admit cases are
// observable through Acquire/Renew, and every lease-end path (release, death,
// expiry) reads as a clear. The fakeHostram carries the exclusion flag (the
// config field the arbiter only reads); the fixture marks "model-coding" excluded
// in the tests via the injected hostram, never asserting a model name in
// production code paths. The full held/clear lifecycle is arbiter12b_test.go.

import (
	"testing"
	"time"
)

// TestINV12ExcludedRenewReportsHostRamPriority is the positive: an excluded
// holder renewing under a verified P1 same-card demand reports yield_reason
// host_ram_priority and yields. This is the authority that interrupts P2-or-
// lower work — and it requires the positive P1 demand, not a boolean yield.
func TestINV12ExcludedRenewReportsHostRamPriority(t *testing.T) {
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("model-coding")
	if res := a.Acquire(req("excl", 3, 1000)); res.State != "granted" {
		t.Fatalf("initial excluded grant must succeed, got %q", res.State)
	}
	// A verified P1 same-card demand (fresh P1 pressure).
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:p1:job-p1", OwnerID: "p1", ClientID: "p1", JobID: "job-p1",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now().Add(-30 * time.Second),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	res := a.Renew(req("excl", 3, 1000))
	if res.State != "renewed" {
		t.Fatalf("renew must succeed, got %q", res.State)
	}
	if !res.Yielded {
		t.Fatalf("excluded holder must yield under P1 demand")
	}
	if res.YieldReason != "host_ram_priority" {
		t.Fatalf("excluded-holder yield under demand must report host_ram_priority, got %q", res.YieldReason)
	}
	if res.YieldPriority != 1 {
		t.Fatalf("excluded-holder yield priority must be the demand's (1), got %d", res.YieldPriority)
	}
}

// TestINV12ExcludedRenewNoDemandKeepsLease is the paired negative: without the
// positive P1 demand the excluded holder keeps its lease — a boolean yield alone
// is not the authority to interrupt (INV-arbiter-12).
func TestINV12ExcludedRenewNoDemandKeepsLease(t *testing.T) {
	a, _, _, _, hs := newArb(t, false)
	hs.excluded("model-coding")
	if res := a.Acquire(req("excl", 3, 1000)); res.State != "granted" {
		t.Fatalf("initial excluded grant must succeed, got %q", res.State)
	}
	res := a.Renew(req("excl", 3, 1000))
	if res.State != "renewed" {
		t.Fatalf("renew must succeed, got %q", res.State)
	}
	if res.Yielded {
		t.Fatalf("without a verified P1 demand the excluded holder must not yield, got yield=true")
	}
}

// TestINV12NonExcludedBlockedWhenExclusionHeld is the positive for the host
// lock: once a card is rendering under the exclusion (hostHeld set), a
// non-excluded admission is refused on the card (and, being a per-arbiter
// field, on ALL cards). This serializes non-excluded admission against the
// exclusion.
func TestINV12NonExcludedBlockedWhenExclusionHeld(t *testing.T) {
	a, _, _, _, hs := newArb(t, false)
	hs.excluded("model-coding")
	// An excluded admission takes the host lock.
	if res := a.Acquire(req("excl", 3, 1000)); res.State != "granted" {
		t.Fatalf("excluded admission must succeed, got %q", res.State)
	}
	// A non-excluded admission is now refused by the host lock.
	res := a.Acquire(req("other", 1, 1001))
	if res.State != refusalKindHostLock {
		t.Fatalf("a non-excluded admission must be refused by the host lock, got %q", res.State)
	}
}

// TestINV12ReAcquireExcludedSameOwnerAdmits is the paired positive: re-acquiring
// by the same owner that holds the lock is an admit (the exclusion holder owns
// its own card slot), so the host lock does not block its own re-entry.
func TestINV12ReAcquireExcludedSameOwnerAdmits(t *testing.T) {
	a, _, _, _, hs := newArb(t, false)
	hs.excluded("model-coding")
	if res := a.Acquire(req("excl", 3, 1000)); res.State != "granted" {
		t.Fatalf("excluded admission must succeed, got %q", res.State)
	}
	// Re-acquire by the same owner: admit at the host lock.
	ls := newLeaseState(fixtureCard, newClock().now(), a.checkerFor(fixtureCard))
	bounds, _ := a.reg.CardArbiterBounds(fixtureCard)
	if got, _ := a.hostLockAcquire(ls, req("excl", 3, 1000), nil, bounds); got != "" {
		t.Fatalf("re-acquiring by the same excluded owner must admit, got %q", got)
	}
}

// TestINV12NoExclusionConfigNoHostLock is the paired negative: absent the
// config entry the class does not exist — a non-excluded admission is not
// blocked by any host lock (INV-arbiter-12). We assert the derived host lock
// is never armed by a non-excluded admission.
func TestINV12NoExclusionConfigNoHostLock(t *testing.T) {
	a, _, _, _, _ := newArb(t, false) // no hostram.excluded()
	if res := a.Acquire(req("model-coding-owner", 1, 1001)); res.State != "granted" {
		t.Fatalf("a non-excluded admission must succeed when no exclusion is configured, got %q", res.State)
	}
	// A non-excluded admission never arms the host lock: the derived held
	// state reads free (Held=false, HeldBy empty).
	if heldBy := a.hostLockHolder(a.now()); heldBy != "" {
		t.Fatalf("with no exclusion configured the host lock must never be armed, got holder %q", heldBy)
	}
	if rep := a.Claimable(fixtureCard); rep.HostRAM.Held || rep.HostRAM.HeldBy != "" {
		t.Fatalf("with no exclusion configured the host-RAM mutex must read free, got %+v", rep.HostRAM)
	}
}

// TestINV12CardLocalDemandPressure is the positive for INV-arbiter-10 card
// isolation, exercised in the same file (INV-10): demand pressure on the
// fixture card does not register on the second card.
func TestINV12CardLocalDemandPressure(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	// Seed demand on the fixture card only.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:f:job", OwnerID: "f", ClientID: "f", JobID: "job",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now().Add(-60 * time.Second),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	if !a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("demand must be present on the fixture card")
	}
	if a.demandPressure(secondCard, clk.now()) {
		t.Fatalf("demand pressure must not cross the physical card boundary (INV-arbiter-10)")
	}
}
