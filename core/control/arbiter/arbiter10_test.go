package arbiter

// INV-arbiter-10: Card-local demand, cooldown, affinity and demand pressure do
// not cross physical cards; each card owns its own record. The fixture has two
// governed cards — the fixture card and secondCard — so demand seeded on one is
// invisible to the other.
//
// Reachability: demand pressure and stronger-demand are keyed by card in the
// store and read per-card by the engine, so a claim on the fixture card must be
// invisible to the second card. The flip-hold (INV-arbiter-5) is per-card too:
// a fixture-card demand must not unlock a second-card flip-hold, while the same
// demand on the fixture card unlocks its own flip-hold. These are white-box
// assertions over the card-scoped helpers (the public surface returns no_card
// for secondCard, so the per-card pressure logic is asserted directly).

import (
	"testing"
	"time"
)

// TestINV10DemandPressureCardLocal is the positive: a demand claim on the
// fixture card registers demand pressure there but is invisible on the second
// card (INV-arbiter-10).
func TestINV10DemandPressureCardLocal(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)

	if a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("no demand pressure should exist before seeding")
	}
	if a.demandPressure(secondCard, clk.now()) {
		t.Fatalf("second card should start idle")
	}

	// Seed a resident-demand claim on the fixture card only.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   "c:f:job",
		OwnerID:   "f",
		ClientID:  "f",
		JobID:     "job",
		Priority:  1,
		CreatedAt: clk.now(),
		WaitStart: clk.now().Add(-60 * time.Second),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	if !a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("demand pressure must register on the fixture card")
	}
	if a.demandPressure(secondCard, clk.now()) {
		t.Fatalf("demand pressure must NOT cross to the second card (INV-arbiter-10)")
	}
}

// TestINV10StrongerDemandCardLocal is the paired positive: stronger-demand
// (the renewal demand signal) on the fixture card is not visible to the second
// card, so a holder on the second card never sees the fixture card's demand.
func TestINV10StrongerDemandCardLocal(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)

	if _, ok := a.strongerDemand(secondCard, "holder", 3, clk.now()); ok {
		t.Fatalf("second card should have no demand before seeding")
	}

	// A stronger (P1) claim waits on the fixture card.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   "c:waiter:job",
		OwnerID:   "waiter",
		ClientID:  "waiter",
		JobID:     "job",
		Priority:  1,
		CreatedAt: clk.now(),
		WaitStart: clk.now().Add(-60 * time.Second),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// Fixture card: stronger demand is present.
	if _, ok := a.strongerDemand(fixtureCard, "holder", 3, clk.now()); !ok {
		t.Fatalf("fixture card must have stronger demand")
	}
	// Second card: the fixture card's demand is invisible.
	if _, ok := a.strongerDemand(secondCard, "holder", 3, clk.now()); ok {
		t.Fatalf("second card must NOT see the fixture card's stronger demand (INV-arbiter-10)")
	}
}

// TestINV10FlipHoldCardLocal is the paired positive for the flip-hold
// (INV-arbiter-5): a demand pressure on the fixture card unlocks the fixture
// card's own flip-hold but does NOT unlock a second-card flip-hold. This proves
// the demand-pressure gate is card-local.
func TestINV10FlipHoldCardLocal(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)

	bFixture, _ := a.reg.CardArbiterBounds(fixtureCard)
	bSecond, _ := a.reg.CardArbiterBounds(secondCard)

	// Seed an open flip-hold on each card.
	fh := &holder{
		id: "fh", role: "model-coding", priority: 2, card: fixtureCard,
		phase: LeasePhaseActive, jobID: "job-fh",
		start: clk.now(), expiry: clk.now().Add(900 * time.Second), lastHB: clk.now(),
		flipHoldUntil: clk.now().Add(60 * time.Second),
	}
	sh := &holder{
		id: "sh", role: "model-coding", priority: 2, card: secondCard,
		phase: LeasePhaseActive, jobID: "job-sh",
		start: clk.now(), expiry: clk.now().Add(900 * time.Second), lastHB: clk.now(),
		flipHoldUntil: clk.now().Add(60 * time.Second),
	}

	// Both holds are open before any demand.
	if !a.flipHeld(fh, clk.now(), bFixture) {
		t.Fatalf("fixture flip-hold must be open before demand")
	}
	if !a.flipHeld(sh, clk.now(), bSecond) {
		t.Fatalf("second flip-hold must be open before demand")
	}

	// Seed demand on the fixture card.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID:   "c:f:job",
		OwnerID:   "f",
		ClientID:  "f",
		JobID:     "job",
		Priority:  1,
		CreatedAt: clk.now(),
		WaitStart: clk.now().Add(-60 * time.Second),
	}); err != nil {
		t.Fatalf("insert claim: %v", err)
	}

	// The fixture card's own demand unlocks its own flip-hold.
	if a.flipHeld(fh, clk.now(), bFixture) {
		t.Fatalf("the fixture card's own demand must unlock its flip-hold")
	}
	// The same demand does NOT unlock the second card's flip-hold.
	if !a.flipHeld(sh, clk.now(), bSecond) {
		t.Fatalf("the fixture card's demand must NOT unlock the second card's flip-hold (INV-arbiter-10)")
	}
}

// TestINV10NoCrossCardDemandIdle is the paired negative: with no demand on
// either card, neither card reports demand pressure — the idle state is
// independently owned per card.
func TestINV10NoCrossCardDemandIdle(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if a.demandPressure(fixtureCard, clk.now()) {
		t.Fatalf("fixture card must be idle with no claims")
	}
	if a.demandPressure(secondCard, clk.now()) {
		t.Fatalf("second card must be idle with no claims")
	}
}
