package arbiter

// Read-only claimable-remainders query tests (D20 §3.4 arbiter seam). Every
// case drives a SEEDED arbiter state (fake liveness/vram/hostram + the
// controllable clock — the same substrate the INV-arbiter-1..12 suite uses)
// and asserts the REPORTED data: remainders where a window is running,
// explicit "none" where nothing stands in the way, explicit "unreported"
// where the arbiter cannot bound or interpret the state — never a fabricated
// zero. The suite also pins side-effect freedom: the query mutates nothing
// (not even the aged claims the purging read would delete).
//
// The cooloff cases drive REAL refusals through Acquire: the durable waiting
// claim is the cooloff evidence (INV-arbiter-11), so no fabricated refusal
// rows are seeded anywhere (failures.md Root 2 — production-shaped state
// only).
//
// POS+NEG pairs:
//   - cooloff running (POS: remainder ≈ the claim's remaining freshness
//     bound, shrinking with the clock) / claim expired under the freshness
//     window (NEG: none) / claim consumed by its grant (NEG: none) /
//     claim with no bound to expire under (NEG: unreported);
//   - flip-hysteresis hold (POS: time-to-eligible reported) / hold elapsed
//     (NEG: none);
//   - deferred restore pending (POS: reported) / restored (NEG: none);
//   - host_ram_busy held + queued (POS: reported) / free, withdrawn, aged,
//     unknown and unproven demand (NEG: not queued);
//   - idle clean card (POS: zero/none) / unknown card and unreadable store
//     (NEG: unreported).

import (
	"testing"
	"time"
)

func TestClaimableIdleCleanCardReportsZeroNone(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	rep := a.Claimable(fixtureCard)
	if !rep.Reported {
		t.Fatalf("clean governed card must be reported, got %+v", rep)
	}
	if rep.Cooloff.State != StateNone || rep.Cooloff.Secs != 0 {
		t.Errorf("clean card cooloff = %+v, want none/0", rep.Cooloff)
	}
	if rep.Maintenance.State != StateNone || rep.Maintenance.Secs != 0 {
		t.Errorf("clean card maintenance = %+v, want none/0", rep.Maintenance)
	}
	if rep.FlipHysteresis.State != StateNone || rep.FlipHysteresis.TimeToEligibleSecs != 0 {
		t.Errorf("clean card flip = %+v, want none/0", rep.FlipHysteresis)
	}
	if rep.DeferredRestore.State != StateNone {
		t.Errorf("clean card restore = %+v, want none", rep.DeferredRestore)
	}
	if rep.HostRAM.Held || rep.HostRAM.Queued != 0 {
		t.Errorf("clean card host RAM = %+v, want free with no queued demand", rep.HostRAM)
	}
}

func TestClaimableUnknownCardIsUnreported(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	// NEG: a card the arbiter does not govern at all.
	if rep := a.Claimable("GPU-unknown"); rep.Reported {
		t.Fatalf("unknown card must be unreported (Reported=false), got %+v", rep)
	}
	// NEG: a card in the arbiter's governed set but absent from the registry
	// (no configured bounds — Acquire answers no_card for it, so no claimable
	// state may be read for it either).
	if rep := a.Claimable(secondCard); rep.Reported {
		t.Fatalf("registry-less card must be unreported (Reported=false), got %+v", rep)
	}
}

// TestClaimableCooloffFollowsClaimFreshness is the POS+NEG for the cooloff
// derivation (INV-arbiter-11): the cooloff remainder is the durable waiting
// claim's remaining freshness bound, driven through a REAL refusal — and a
// claim that expires under the window reads none, never a stale remainder.
func TestClaimableCooloffFollowsClaimFreshness(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs live P2 holder: still_expiring, got %q", res.State)
	}

	rep := a.Claimable(fixtureCard)
	if !rep.Reported || rep.Cooloff.State != StateActive {
		t.Fatalf("running cooloff must be active, got %+v", rep)
	}
	if diff := rep.Cooloff.Secs - 120; diff > 0.001 || diff < -0.001 {
		t.Fatalf("cooloff remainder = %v, want ≈120 (the claim's freshness bound, refusal_fresh_secs)", rep.Cooloff.Secs)
	}

	// The remainder shrinks with the clock — it is a live remainder, not a
	// stored constant.
	clk.advance(50 * time.Second)
	rep = a.Claimable(fixtureCard)
	if diff := rep.Cooloff.Secs - 70; diff > 0.001 || diff < -0.001 {
		t.Fatalf("cooloff remainder after 50s = %v, want ≈70", rep.Cooloff.Secs)
	}

	// NEG: past its freshness window the claim expires (INV-arbiter-11) and
	// the cooloff reads none — a reported absence, not a stale remainder.
	clk.advance(71 * time.Second)
	rep = a.Claimable(fixtureCard)
	if rep.Cooloff.State != StateNone || rep.Cooloff.Secs != 0 {
		t.Fatalf("expired-claim cooloff = %+v, want none/0", rep.Cooloff)
	}
}

// TestClaimableCooloffNoneAfterClaimConsumed is the paired NEG through the
// real lifecycle: once the waiting claim is consumed by the grant that admits
// its owner, nothing is refusing and the cooloff reads none — "none" means
// genuinely nothing stands in the way, not "no data".
func TestClaimableCooloffNoneAfterClaimConsumed(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs live P2 holder: still_expiring, got %q", res.State)
	}
	if rep := a.Claimable(fixtureCard); rep.Cooloff.State != StateActive {
		t.Fatalf("cooloff while the claim waits = %+v, want active", rep.Cooloff)
	}
	// The holder dies; w wins the card — its grant consumes its own claim.
	a.liveness.(*fakeLiveness).markGone(1000)
	if res := a.Acquire(req("w", 1, 1001)); res.State != "granted" {
		t.Fatalf("w must win after the holder is reaped, got %q", res.State)
	}
	rep := a.Claimable(fixtureCard)
	if rep.Cooloff.State != StateNone || rep.Cooloff.Secs != 0 {
		t.Fatalf("consumed-claim cooloff = %+v, want none/0 (nothing is refusing)", rep.Cooloff)
	}
}

// TestClaimableCooloffUnboundedWhenNoFreshnessWindow is the NEG for the
// unbounded state: thirdCard's bounds carry no refusal_fresh_secs, so a live
// waiting claim can never expire under a freshness window — its cooloff is
// real but unbounded and reads unreported, never a fabricated zero. The claim
// contrast (claimless card reads none) keeps "none" and "unreported"
// distinguishable.
func TestClaimableCooloffUnboundedWhenNoFreshnessWindow(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000

	// NEG contrast: with no waiting claim the same card reads none.
	if rep := a.Claimable(thirdCard); rep.Cooloff.State != StateNone {
		t.Fatalf("claimless thirdCard cooloff = %+v, want none", rep.Cooloff)
	}

	if res := a.Acquire(reqOn(thirdCard, "holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder on thirdCard: %v", res.State)
	}
	if res := a.Acquire(reqOn(thirdCard, "w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter on thirdCard: still_expiring, got %q", res.State)
	}

	rep := a.Claimable(thirdCard)
	if !rep.Reported {
		t.Fatalf("thirdCard state itself is readable, got %+v", rep)
	}
	if rep.Cooloff.State != StateUnreported {
		t.Fatalf("unbounded cooloff = %+v, want state %q (no freshness window to expire under)", rep.Cooloff, StateUnreported)
	}
}

func TestClaimableFlipHoldAndDeferredRestore(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	seedReleasedFlipHolder(t, a, clk, "h", 2, 60*time.Second)

	rep := a.Claimable(fixtureCard)
	if rep.FlipHysteresis.State != StateActive {
		t.Fatalf("open flip-hold must be active, got %+v", rep.FlipHysteresis)
	}
	if diff := rep.FlipHysteresis.TimeToEligibleSecs - 60; diff > 0.001 || diff < -0.001 {
		t.Fatalf("time-to-eligible = %v, want ≈60 (the hold window remainder)", rep.FlipHysteresis.TimeToEligibleSecs)
	}
	if rep.FlipHysteresis.DemandPressure {
		t.Fatalf("no waiting claim exists, want DemandPressure false, got %+v", rep.FlipHysteresis)
	}
	// Deferred restore: the unit is not restarted after the borrower's
	// release — pending, riding the same hold window.
	if rep.DeferredRestore.State != StateActive {
		t.Fatalf("deferred restore must be pending, got %+v", rep.DeferredRestore)
	}
	if diff := rep.DeferredRestore.RemainderSecs - 60; diff > 0.001 || diff < -0.001 {
		t.Fatalf("deferred restore remainder = %v, want ≈60 (the hold window)", rep.DeferredRestore.RemainderSecs)
	}

	// POS: a waiting claim is resident-demand pressure — reported as data
	// (the hold may unlock early), never acted on here.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:w", OwnerID: "w", ClientID: "w", Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed wait claim: %v", err)
	}
	rep = a.Claimable(fixtureCard)
	if !rep.FlipHysteresis.DemandPressure {
		t.Fatalf("waiting claim must report demand pressure, got %+v", rep.FlipHysteresis)
	}

	// NEG: past the hold window both aspects read none — elapsed is not held.
	clk.advance(61 * time.Second)
	rep = a.Claimable(fixtureCard)
	if rep.FlipHysteresis.State != StateNone || rep.FlipHysteresis.TimeToEligibleSecs != 0 {
		t.Fatalf("elapsed flip-hold = %+v, want none/0", rep.FlipHysteresis)
	}
	if rep.DeferredRestore.State != StateNone {
		t.Fatalf("restore after the hold elapsed = %+v, want none", rep.DeferredRestore)
	}
}

// seedExcludedOwnerRow persists the claim owner's own lease row so the claim
// is attributable demand (the row carries the role the exclusion class is
// keyed on, and the identity the live-owner proof re-verifies).
func seedExcludedOwnerRow(t *testing.T, a *Arbiter, clk *fakeClock, owner, role string, pid int, startTicks int64) {
	t.Helper()
	if err := a.store.insert(&holder{
		id: owner, role: role, priority: 2, card: fixtureCard,
		phase: LeasePhaseActive, jobID: "job-" + owner,
		start: clk.now(), expiry: clk.now().Add(900 * time.Second), lastHB: clk.now(),
		claimedPID: pid, claimedStartTicks: startTicks,
		livePID: pid, liveStartTicks: startTicks,
	}, fixtureCard); err != nil {
		t.Fatalf("seed owner row: %v", err)
	}
}

func TestClaimableHostRAMMutex(t *testing.T) {
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")

	// POS held: the global host-RAM exclusion lock is held by a live
	// exclusion-class lease (INV-arbiter-12, derived state) — reported as
	// held, with its holder. The owner's own row carries the exclusion class
	// and the identity the live-owner proof re-verifies (fakeLiveness: pid
	// 1000 -> start 999); it is both the lock holder and the queued claim's
	// owner (the demand's holder carries lease activity).
	seedExcludedOwnerRow(t, a, clk, "excluded-runtime-owner", "excluded-runtime-125b", 1000, 999)
	rep := a.Claimable(fixtureCard)
	if !rep.Reported || !rep.HostRAM.Held || rep.HostRAM.HeldBy != "excluded-runtime-owner" {
		t.Fatalf("held host lock = %+v, want held by excluded-runtime-owner", rep)
	}

	// POS queued: a non-withdrawn waiting claim whose owner is in the
	// exclusion class and proves live is demand queued behind the lock.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:excluded-runtime-owner", OwnerID: "excluded-runtime-owner", ClientID: "excluded-runtime-owner",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed queued claim: %v", err)
	}
	rep = a.Claimable(fixtureCard)
	if rep.HostRAM.Queued != 1 {
		t.Fatalf("host RAM queued = %d, want 1 (the excluded waiting claim)", rep.HostRAM.Queued)
	}

	// NEG: unknown demand is not authority (INV-arbiter-12) — a claim whose
	// owner carries no row at all is never counted.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:ghost", OwnerID: "ghost", ClientID: "ghost",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed unknown claim: %v", err)
	}
	if rep = a.Claimable(fixtureCard); rep.HostRAM.Queued != 1 {
		t.Fatalf("host RAM queued = %d, want 1 (unknown demand is not authority)", rep.HostRAM.Queued)
	}

	// NEG: unproven demand is not authority (INV-arbiter-12) — an excluded
	// owner row whose recorded identity is not a live process (pid 1005 is
	// absent from the liveness source) never counts.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:dead", OwnerID: "dead-owner", ClientID: "dead-owner",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed unproven claim: %v", err)
	}
	seedExcludedOwnerRow(t, a, clk, "dead-owner", "excluded-runtime-125b", 1005, 4242)
	if rep = a.Claimable(fixtureCard); rep.HostRAM.Queued != 1 {
		t.Fatalf("host RAM queued = %d, want 1 (unproven demand is not authority)", rep.HostRAM.Queued)
	}

	// NEG: a proven-live claim whose owner is not in the exclusion class is
	// not exclusion demand.
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:other", OwnerID: "other-owner", ClientID: "other-owner",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
	}); err != nil {
		t.Fatalf("seed non-excluded claim: %v", err)
	}
	seedExcludedOwnerRow(t, a, clk, "other-owner", "model-coding-4", 1001, 888)
	if rep = a.Claimable(fixtureCard); rep.HostRAM.Queued != 1 {
		t.Fatalf("host RAM queued = %d, want 1 (non-excluded demand is not exclusion demand)", rep.HostRAM.Queued)
	}

	// NEG: withdrawn and aged demand is not queued (INV-arbiter-11).
	if err := a.store.setClaimWithdrawn(fixtureCard, "c:excluded-runtime-owner"); err != nil {
		t.Fatalf("withdraw claim: %v", err)
	}
	if err := a.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:aged", OwnerID: "excluded-runtime-owner", ClientID: "excluded-runtime-owner",
		Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now().Add(-400 * time.Second),
	}); err != nil {
		t.Fatalf("seed aged claim: %v", err)
	}
	rep = a.Claimable(fixtureCard)
	if rep.HostRAM.Queued != 0 {
		t.Fatalf("host RAM queued = %d, want 0 (withdrawn and aged demand is not demand)", rep.HostRAM.Queued)
	}
}

func TestClaimableUnreadableStoreIsUnreported(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if err := a.store.close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if rep := a.Claimable(fixtureCard); rep.Reported {
		t.Fatalf("unreadable state must be unreported (Reported=false), got %+v", rep)
	}
}

// TestClaimableIsSideEffectFree pins the read-only contract: two reads report
// the identical data and the query mutates nothing — in particular it does NOT
// purge the aged wait claim (the purging read would delete it; this query's
// claims read arms no purge).
func TestClaimableIsSideEffectFree(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant holder: %v", res.State)
	}
	if res := a.Acquire(req("w", 1, 1001)); res.State != "yielded" {
		t.Fatalf("P1 waiter vs live P2 holder: still_expiring, got %q", res.State)
	}
	// Age the claim past its freshness window WITHOUT any mutating read in
	// between: it is expired but still recorded (only the purging read or a
	// grant removes it).
	clk.advance(130 * time.Second)

	first := a.Claimable(fixtureCard)
	second := a.Claimable(fixtureCard)
	if first != second {
		t.Fatalf("two reads differ:\nfirst  %+v\nsecond %+v", first, second)
	}

	// The aged claim must still exist: a mutating read would have purged it.
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("read claims: %v", err)
	}
	found := false
	for _, c := range claims {
		if c.ClaimID == claimID("w", "job-w") {
			found = true
		}
	}
	if !found {
		t.Fatalf("aged claim vanished: the claimable query mutated store state")
	}
	// And the holder rows are untouched.
	if row, ok, err := a.store.ownerState("holder"); err != nil || !ok || row.ownerID != "holder" {
		t.Fatalf("holder row mutated: ok=%v err=%v row=%+v", ok, err, row)
	}
}
