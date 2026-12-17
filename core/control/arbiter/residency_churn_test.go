package arbiter

// The residency/placement churn fix (operator 2026-10-30, "no GPU idle while
// work is queued"): the flip-hold must not bar queued render demand on a
// physically free card, a model re-placement must not mint a fresh
// multi-minute hold while render demand is waiting, and the refusal classes
// must be truthful (the live refusals read `other_refusal`).

import (
	"testing"
	"time"
)

// seedReleasedHold plants a RELEASED holder with an open flip-hold on the
// fixture card — the physically-free-with-hold state the live churn produced
// (the shared seedReleasedFlipHolder helper plants an active row).
func seedReleasedHold(t *testing.T, a *Arbiter, clk *fakeClock, owner string, prio, pid int, holdFor time.Duration) {
	t.Helper()
	h := &holder{
		id: owner, role: "model-coding", priority: prio, card: fixtureCard,
		phase: LeasePhaseActive, released: true,
		jobID:             "job-" + owner,
		start:             clk.now().Add(-time.Minute),
		expiry:            clk.now().Add(900 * time.Second),
		lastHB:            clk.now(),
		claimedPID:        pid,
		claimedStartTicks: 999,
		livePID:           pid,
		liveStartTicks:    999,
		flipHoldUntil:     clk.now().Add(holdFor), // the observed multi-minute hold
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed released hold: %v", err)
	}
}

// TestRenderGrantsPromptlyOnPhysicallyFreeCard is acceptance (a): with model
// residency idle and the card physically free — a released row's open
// flip-hold being the only thing left — a render claim grants at once, at any
// priority (the hold defers the restore; it may never idle the card).
func TestRenderGrantsPromptlyOnPhysicallyFreeCard(t *testing.T) {
	for _, prio := range []int{1, 5} {
		a, clk, _, _, _ := newArb(t, false)
		seedReleasedHold(t, a, clk, "model", 3, 1000, 600*time.Second)
		if res := a.Acquire(req("render", prio, 1001)); res.State != "granted" {
			t.Fatalf("P%d render on a physically free card with idle residency = %q, want granted", prio, res.State)
		}
	}
}

// TestRePlacementDoesNotBarQueuedRenderDemand is acceptance (b) — the
// operator's pinned scenario (place -> hold -> release -> re-place within
// seconds -> render demand still grants): queued render demand survives the
// model's re-placement, the re-placement mints no hold over it, and the card
// turns over to the render.
func TestRePlacementDoesNotBarQueuedRenderDemand(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)

	// The model places (its batch phase starts) and queued render demand
	// arrives behind it: the strictly-more-urgent render takes the
	// cooperative-yield path, which records the durable waiting claim
	// (INV-arbiter-11 — the same way the live flow records it).
	if res := a.Acquire(req("model", 3, 1000)); res.State != "granted" {
		t.Fatalf("model placement = %q, want granted", res.State)
	}
	if res := a.Acquire(req("render", 1, 1001)); res.State != "yielded" || !res.Yielded {
		t.Fatalf("queued P1 render behind the live model = %q, want the cooperative yield (never a bar)", res.State)
	}

	// The model releases (its batch phase ends), then RE-PLACES within
	// seconds. The re-placement must not mint a fresh multi-minute hold over
	// the already-queued render demand.
	if res := a.Release(req("model", 3, 1000)); res.State != "released" {
		t.Fatalf("model release = %q, want released", res.State)
	}
	if res := a.Acquire(req("model", 3, 1000)); res.State != "granted" {
		t.Fatalf("model re-placement = %q, want granted", res.State)
	}
	row, ok, err := a.store.ownerState("model")
	if err != nil || !ok {
		t.Fatalf("re-placed model row: ok=%v err=%v", ok, err)
	}
	if !row.flipHoldUntil.IsZero() {
		t.Fatalf("re-placement minted a flip-hold until %s with render demand queued — the churn that starved renders", row.flipHoldUntil)
	}

	// The queued render is never barred: it takes the card at the model's
	// bounded step (the cooperative yield), then grants on release.
	if res := a.Acquire(req("render", 1, 1001)); res.State != "granted" && !(res.State == "yielded" && res.Yielded) {
		t.Fatalf("queued P1 render behind the re-placed model = %q, want granted or the cooperative yield", res.State)
	}
	if rel := a.Release(req("model", 3, 1000)); rel.State != "released" {
		t.Fatalf("model release after yield = %q, want released", rel.State)
	}
	if res := a.Acquire(req("render", 1, 1001)); res.State != "granted" {
		t.Fatalf("render after the model's bounded step = %q, want granted", res.State)
	}
}

// TestFlipHoldNotMintedWhileDemandWaits pins the mint rule at its owner
// (nextFlipHold — the mutation target): a placement over a flip-chain anchor
// mints the one-time anti-flap hold when nothing waits, and mints NOTHING
// while queued demand is waiting on the card.
func TestFlipHoldNotMintedWhileDemandWaits(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	a.disarmResident(fixtureCard) // the resident is not active: the mint branch
	a.flips[fixtureCard] = newFlipTracker("anchor", clk.now(), 600)

	if got := a.nextFlipHold(fixtureCard, nil, clk.now()); got.IsZero() {
		t.Fatalf("the one-time anti-flap hold must mint when nothing waits")
	}
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "claim-render", OwnerID: "render", Priority: 1,
		CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("insert render claim: %v", err)
	}
	if got := a.nextFlipHold(fixtureCard, nil, clk.now()); !got.IsZero() {
		t.Fatalf("a placement minted hold-until %s with render demand queued", got)
	}
}

// TestRefusalClassesTruthful pins the wire refusal classes (the live refusals
// read `other_refusal` for the first two — the mis-class that mis-routes the
// clients' deferral pacing).
func TestRefusalClassesTruthful(t *testing.T) {
	if got := refusedByControl(refusalKindStillExpiring); got != "holder_not_yielded" {
		t.Errorf("still_expiring class = %q, want holder_not_yielded (not other_refusal)", got)
	}
	if got := refusedByControl(refusalKindDeferred); got != "flip_hysteresis" {
		t.Errorf("deferred class = %q, want flip_hysteresis (the class the clients pace on)", got)
	}
	if got := refusedByControl(refusalKindOther); got != "other_refusal" {
		t.Errorf("the unclassified store failure must stay other_refusal, got %q", got)
	}
}
