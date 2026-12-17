package arbiter

// INV-arbiter-6: Before loading a card, the arbiter positively proves exact-card
// free VRAM at the effective floor — the greater of the card's configured
// vram_floor_mb and the request's min_vram_mb — after stop-wait; free VRAM below
// the floor, or unreadable/unproven, stays fenced until proven free.
//
// Reachability: a grant-over-yield (flip) is unreachable through the public API,
// but the VRAM-proving gate (grant.go) runs on the grant-over-empty-card path,
// which IS reachable. The floor is the greater of the fixture card's configured
// floor (30000 MB) and the request's min_vram_mb. This suite drives the gate
// through Acquire and through the white-box probe/drain helpers.

import (
	"testing"
)

// TestINV6AboveFloorGrants is the positive: free VRAM at the card floor (30000)
// proves the card loads (INV-arbiter-6).
func TestINV6AboveFloorGrants(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 30000 // exactly the card floor
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("VRAM at the card floor must prove the card loads, got %q", res.State)
	}
}

// TestINV6EffectiveFloorRisesWithMinVRAM is the paired positive for the effective
// floor: a request asking min_vram_mb above the card floor raises the floor to
// that value, which the probe still clears.
func TestINV6EffectiveFloorRisesWithMinVRAM(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 40000
	req := req("h", 2, 1000)
	req.MinVRAMMB = 40000 // above the 30000 card floor
	if got := a.effectiveFloor(fixtureCard, req); got != 40000 {
		t.Fatalf("effective floor must be the greater of card floor and min_vram_mb, got %d", got)
	}
	if res := a.Acquire(req); res.State != "granted" {
		t.Fatalf("VRAM above the raised effective floor must grant, got %q", res.State)
	}
}

// TestINV6BelowFloorFenced is the paired negative: free VRAM below the effective
// floor stays fenced (INV-arbiter-6).
func TestINV6BelowFloorFenced(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 20000 // below the 30000 card floor
	if res := a.Acquire(req("h", 2, 1000)); res.State != "insufficient_vram" {
		t.Fatalf("VRAM below the card floor must fence with insufficient_vram, got %q", res.State)
	}
}

// TestINV6BelowRaisedFloorFenced is the paired negative for the effective floor:
// VRAM between the card floor and a higher request min_vram_mb is below the
// effective floor and stays fenced.
func TestINV6BelowRaisedFloorFenced(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 35000 // above card floor (30000) but below the request's 40000
	req := req("h", 2, 1000)
	req.MinVRAMMB = 40000
	if res := a.Acquire(req); res.State != "insufficient_vram" {
		t.Fatalf("VRAM below the raised effective floor must fence, got %q", res.State)
	}
}

// TestINV6UnreadableFenced is the paired negative for an unreadable probe: the
// arbiter never fabricates a zero from an unproven measurement — it stays fenced
// (INV-arbiter-6).
func TestINV6UnreadableFenced(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.unreadable = true
	if res := a.Acquire(req("h", 2, 1000)); res.State != "insufficient_vram" {
		t.Fatalf("an unreadable probe must fence with insufficient_vram, got %q", res.State)
	}
}

// TestINV6UnprovenProbeIsFenced is the paired negative for a nil probe: a nil
// vram probe is unproven (fenced), never a fabricated zero (INV-arbiter-6).
func TestINV6UnprovenProbeIsFenced(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	a.vram = nil
	if res := a.Acquire(req("h", 2, 1000)); res.State != "insufficient_vram" {
		t.Fatalf("a nil vram probe must fence with insufficient_vram, got %q", res.State)
	}
	// The white-box gate: probeVRAM returns the unproven error.
	if _, err := a.probeVRAM(fixtureCard, 0, newClock().now()); err == nil {
		t.Fatalf("probeVRAM with a nil probe must return the unproven error, got nil")
	}
}

// TestINV8ReapWaitsForObservableVRAM is the white-box gate of the reap
// (INV-arbiter-8): a real reading clears it, a negative or unreadable one
// fences. The floor is the next grant's to prove (INV-arbiter-6).
func TestINV8ReapWaitsForObservableVRAM(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 30000
	if !a.vramObservable(fixtureCard, newClock().now()) {
		t.Fatalf("a real VRAM reading must clear the reap")
	}
	vr.free[fixtureCard] = -1
	if a.vramObservable(fixtureCard, newClock().now()) {
		t.Fatalf("a negative VRAM reading is not an observation")
	}
	vr.unreadable = true
	if a.vramObservable(fixtureCard, newClock().now()) {
		t.Fatalf("an unreadable VRAM reading must stay fenced (INV-arbiter-6)")
	}
}
