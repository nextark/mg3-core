package arbiter

// D1 (lane-a audit, 2026-11-01 — released-lease re-animation): a RELEASED row
// persists only as the flip-hold anchor (INV-arbiter-5); it is no longer a
// live lease. Renewal used to answer "renewed" and re-anchor its TTL, so the
// owner believed it still held the card while the status read showed no lease
// (the live anomaly: the row was renewed while released=1 and a foreign grant
// landed on the same card). These tests pin (1) renew-after-release is refused
// with the named "nothing is held" answer and the row stays released with its
// TTL un-advanced, (2) an ACTIVE lease still renews (the different-correct-
// outcome contrast), (3) the owner re-acquires fresh instead of re-animating,
// and (4) the ONE holder rule: a released row holds only while its flip-hold
// window is open — never via a live PID (holdsNow matches leaseLive).

import (
	"testing"
	"time"
)

// TestRenewReleasedLeaseNeverReanimates is the D1 pair: renew-after-release is
// refused (POS), the released row's TTL and start are untouched (POS), and the
// lease stays released (POS). On the old code the renewal answered "renewed"
// and re-anchored expiry — this test fails there.
func TestRenewReleasedLeaseNeverReanimates(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	if res := a.Release(req("h", 2, 1000)); res.State != "released" {
		t.Fatalf("release = %q, want released", res.State)
	}
	before, ok, err := a.store.ownerState("h")
	if err != nil || !ok || !before.released {
		t.Fatalf("the released debt row must persist, ok=%v err=%v row=%+v", ok, err, before)
	}

	res := a.Renew(req("h", 2, 1000))
	if res.State == "renewed" {
		t.Fatalf("a renewal must NEVER re-animate a released lease, got %q", res.State)
	}
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("renew-after-release must answer the named 'nothing is held' refusal (%s), got %q", refusalKindOwnerUnproven, res.State)
	}

	after, ok, err := a.store.ownerState("h")
	if err != nil || !ok {
		t.Fatalf("the released row must persist through the refused renewal, ok=%v err=%v", ok, err)
	}
	if !after.released {
		t.Fatalf("the lease must stay released after a refused renewal, row=%+v", after)
	}
	if !after.expiry.Equal(before.expiry) || !after.start.Equal(before.start) || !after.lastHeartbeat.Equal(before.lastHeartbeat) {
		t.Fatalf("the refused renewal must not refresh the lease clock: before=%+v after=%+v", before, after)
	}
}

// TestRenewAfterReleaseThenReacquireIsFresh is the D1 negative-case completion:
// the refused renewal's owner path is re-acquire — a fresh grant mints a LIVE
// lease (released cleared), never an animation of the old row.
func TestRenewAfterReleaseThenReacquireIsFresh(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	a.Release(req("h", 2, 1000))
	if res := a.Renew(req("h", 2, 1000)); res.State == "renewed" {
		t.Fatalf("a renewal must never re-animate a released lease")
	}
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("the owner must re-acquire fresh, got %q", res.State)
	}
	row, ok, err := a.store.ownerState("h")
	if err != nil || !ok {
		t.Fatalf("ownerState: ok=%v err=%v", ok, err)
	}
	if row.released {
		t.Fatalf("a re-acquire must mint a live lease (released cleared), row=%+v", row)
	}
	// The fresh lease renews normally again (the correct-outcome contrast).
	if res := a.Renew(req("h", 2, 1000)); res.State != "renewed" {
		t.Fatalf("renew of the fresh lease = %q, want renewed", res.State)
	}
}

// TestRenewActiveLeaseStillRenews is the correct-outcome contrast: an ACTIVE,
// live lease renews exactly as before.
func TestRenewActiveLeaseStillRenews(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	if res := a.Renew(req("h", 2, 1000)); res.State != "renewed" {
		t.Fatalf("renew of an active lease = %q, want renewed", res.State)
	}
}

// TestReleasedRowHoldsOnlyWithinFlipHold pins the ONE holder rule (types.go
// holdsNow — D1's complicit half / lane-a D6): a released row HOLDS only while
// its flip-hold window is open (INV-arbiter-5), matching its doc and differing
// from leaseLive's lease question. A live PID alone never keeps a released
// lease alive; an ACTIVE row's rule is unchanged. The paired ROW-LIFETIME rule
// (retained — what keeps the row present as the restore-debt anchor / resume
// evidence) is pinned alongside: a released row is retained without holding.
func TestReleasedRowHoldsOnlyWithinFlipHold(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_730_000_000, 0).UTC()
	checker := newLivenessChecker(newFakeLiveness(), 180)
	live := func() *holder {
		return &holder{
			phase: LeasePhaseActive,
			// A recorded AND verified live identity — liveness is not the
			// question here; releasedness is.
			claimedPID: 1000, claimedStartTicks: 999,
			livePID: 1000, liveStartTicks: 999,
			expiry: now.Add(900 * time.Second),
		}
	}

	released := live()
	released.released = true
	if released.holdsNow(checker, now) {
		t.Fatalf("a released row with no flip-hold window must not hold (a live PID is not a live lease)")
	}
	if !released.retained(checker, now) {
		t.Fatalf("a released row within its bounds is retained (the restore-debt anchor / resume evidence) even while not holding")
	}

	openHold := live()
	openHold.released = true
	openHold.flipHoldUntil = now.Add(30 * time.Second)
	if !openHold.holdsNow(checker, now) {
		t.Fatalf("a released row holds while its flip-hold window is open")
	}

	elapsedHold := live()
	elapsedHold.released = true
	elapsedHold.flipHoldUntil = now.Add(-time.Second)
	if elapsedHold.holdsNow(checker, now) {
		t.Fatalf("a released row stops holding once its flip-hold window elapsed")
	}

	active := live()
	if !active.holdsNow(checker, now) {
		t.Fatalf("an active live unexpired lease must hold (unchanged rule)")
	}

	// NEG: outside its bounds (identity gone) the released row is no longer
	// retained — the reap/debt path owns it from there.
	gone := live()
	gone.released = true
	gone.livePID = 0
	if gone.retained(checker, now) {
		t.Fatalf("a released row whose owner identity is gone is a reap candidate, not retained")
	}
}

// TestReleasedNoHoldRowDoesNotBlockOwedRestore pins the one behavioral
// consequence of truthful holdsNow: a released row with NO open flip-hold does
// not own the card, so it must not delay the owed restore's ship (the original's
// no-flap condition is "the card is clear of live holders" — a released debt
// anchor is not one). On the old code its holdsNow fall-through read "busy"
// and the restore waited out the row's TTL.
func TestReleasedNoHoldRowDoesNotBlockOwedRestore(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("debtor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	if res := a.Release(req("debtor", 2, 1000)); res.State != "released" {
		t.Fatalf("release = %q, want released", res.State)
	}
	// The debt is recorded (as the reap/unlock paths record it) while the
	// released row still sits on the card.
	a.notePendingRestore(fixtureCard, "debtor", clk.now().Add(-30*time.Second))
	clk.advance(a.cardRestoreGrace(fixtureCard)) // the grace is its own law (restore_grace_test.go)
	if g := a.takePendingRestore(); g == nil {
		t.Fatalf("a released row with no open flip-hold must not block the owed restore")
	}
}
