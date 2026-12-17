package arbiter

import (
	"testing"
	"time"
)

// seedLiveExternalFlipHolder seeds a LIVE external (unit-less) holder that was
// granted right after a flip, so its row carries an open flip-hold — the row
// class every Persona-A grant over a resident LLM produced on 2026-11-04.
func seedLiveExternalFlipHolder(t *testing.T, a *Arbiter, clk *fakeClock, id string, prio int, holdFor time.Duration) {
	t.Helper()
	h := &holder{
		id: id, role: "", priority: prio, card: fixtureCard,
		phase:             LeasePhaseActive,
		start:             clk.now().Add(-time.Minute),
		expiry:            clk.now().Add(30 * time.Minute),
		lastHB:            clk.now(),
		claimedPID:        1000,
		claimedStartTicks: 999,
		livePID:           1000,
		liveStartTicks:    999,
		flipAnchorTS:      clk.now().Add(-time.Minute),
		flipHoldUntil:     clk.now().Add(holdFor),
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

// TestLiveHolderSurvivesFlipHoldUnlock pins PLAN.md F1 (incident 2026-11-04,
// O1/O2): a live, unreleased holder whose flip-hold window has ELAPSED is not
// reaped by a weaker managed acquire. The acquire is refused and the lease row
// is still there, still unreleased.
func TestLiveHolderSurvivesFlipHoldUnlock(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.SetBlockingProcsProbe(func(card string) (int, error) { return 2, nil }) // the GPU is working
	seedLiveExternalFlipHolder(t, a, clk, "gpu-persona-a-live", 2, 60*time.Second)
	clk.advance(61 * time.Second) // the hold window has elapsed

	res := a.Acquire(req("producers", 3, 1002)) // a weaker managed request
	if res.State == "granted" {
		t.Fatalf("a weaker managed request took a card held by a live external lease: %q", res.State)
	}
	if res.Grant != nil {
		t.Fatalf("a refused acquire over a live holder must ship no runtime grant, got decision %q", res.Grant.Decision)
	}
	row, exists, err := a.store.ownerState("gpu-persona-a-live")
	if err != nil || !exists {
		t.Fatalf("the live holder's row was removed by the unlock (exists=%v err=%v)", exists, err)
	}
	if row.released {
		t.Fatal("the live holder's row was marked released by a third party's acquire")
	}
	// Its own renewal still succeeds: the lease is intact end to end.
	r := req("gpu-persona-a-live", 2, 1000)
	r.Unit = ""
	if res := a.Renew(r); res.State != "renewed" {
		t.Fatalf("the live holder's renew = %q, want renewed", res.State)
	}
}

// TestLiveHolderSurvivesDemandPressureUnlock is the other unlock trigger:
// waiting demand on the card (a fresh same-card claim) with the hold still
// open. An equal-priority managed request gets the cooperative yield, never
// the holder's row.
func TestLiveHolderSurvivesDemandPressureUnlock(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.SetBlockingProcsProbe(func(card string) (int, error) { return 2, nil })
	seedLiveExternalFlipHolder(t, a, clk, "gpu-persona-a-live", 2, 600*time.Second)

	first := a.Acquire(req("persona-m", 2, 1002)) // records a waiting claim: demand pressure
	if first.State == "granted" {
		t.Fatalf("an equal-priority managed request took a live external lease's card: %q", first.State)
	}
	clk.advance(10 * time.Second)
	second := a.Acquire(req("persona-m", 2, 1002)) // the hold is now "unlocked" by demand pressure
	if second.State != "yielded" || !second.Yielded {
		t.Fatalf("second acquire = %q (yielded=%v), want the cooperative yield at the holder's boundary", second.State, second.Yielded)
	}
	if second.Grant != nil {
		t.Fatalf("the yield answer must not carry a restore start, got %q", second.Grant.Decision)
	}
	if _, exists, _ := a.store.ownerState("gpu-persona-a-live"); !exists {
		t.Fatal("demand pressure reaped a live external holder")
	}
}

// TestReleasedHolderStillUnlocks keeps INV-arbiter-5's positive: the unlock
// still removes a RELEASED restore anchor once its hold elapsed.
func TestReleasedHolderStillUnlocks(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)
	clk.advance(61 * time.Second)
	if res := a.Acquire(req("w", 2, 1002)); res.State != "granted" {
		t.Fatalf("after the hold elapsed a fresh request must win the free card, got %q", res.State)
	}
	if _, exists, _ := a.store.ownerState("h"); exists {
		t.Fatal("the released anchor must be reaped once the hold unlocks")
	}
}
