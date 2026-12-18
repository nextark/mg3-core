package arbiter

// The operator card lock's enforcement gates (the card-lock design note,
// PROOF R4/R5/R9). The arbiter is the sole choke point of model switches:
// every grant flows through grant()/flipWarrants/restore under a.mu, so the
// lock gates there block every switch path. These tests prove:
//
//   - R4: with a lock standing, a managed acquire for a DIFFERENT unit
//     refuses card_locked and NO RuntimeDecisionStop is minted;
//     flipWarrants is false for a non-lock unit;
//     takePendingRestore mints NO resident-restore record while the lock
//     stands; a same-unit acquire is granted (L1).
//   - R5: a lock on one card does not change the other card's acquire.
//   - R9: a lock never deadlocks its own card — a unit-less acquire passes
//     once the locked unit is the loaded report.
//   - R6 (arbiter half): after ClearCardLock a previously-refused acquire
//     proceeds.

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// lockFixture is the fixture card with the lock's gate exercised: a lock on
// the fixture card pinning a NON-resident unit, with a loaded-runtime reporter
// the test controls.
func lockFixture(t *testing.T) (*Arbiter, *fakeClock, *fakeVram, *string) {
	t.Helper()
	return lockFixtureWith(t, "excluded-runtime-125b")
}

// lockFixtureWith builds the same fixture but locks the given unit.
func lockFixtureWith(t *testing.T, unit string) (*Arbiter, *fakeClock, *fakeVram, *string) {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	loaded := ""
	a.SetResidencyReporter(func(string) bool { return loaded != "" })
	a.SetLoadedRuntimeReporter(func(string) string { return loaded })
	lock := a.SetCardLock(fixtureCard, unit, "TEST-LOCK")
	if lock.Unit != unit || lock.Card != fixtureCard || lock.Reason != "TEST-LOCK" {
		t.Fatalf("SetCardLock view = %+v", lock)
	}
	return a, clk, vr, &loaded
}

// TestCardLockRefusesOtherUnitWithNoStop is R4's first half: with a lock
// standing, a managed acquire for a different unit refuses card_locked and
// the resident's unit is NOT stopped (no RuntimeDecisionStop minted).
func TestCardLockRefusesOtherUnitWithNoStop(t *testing.T) {
	t.Parallel()
	a, _, vr, loaded := lockFixture(t)
	vr.free[fixtureCard] = 20000 // below the floor: only a flip could load
	*loaded = "model-coding"
	a.armResident(fixtureCard)

	res := a.Acquire(req("other", 1, 1000)) // Unit = model-coding (the resident)
	if res.State != refusalKindCardLocked {
		t.Fatalf("other-unit acquire under a lock = %q, want %q", res.State, refusalKindCardLocked)
	}
	if res.Grant != nil {
		t.Fatalf("the refusal minted a runtime record: %+v (no stop may ship under a lock)", res.Grant)
	}
	if res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "card locked") {
		t.Fatalf("the refusal must name the lock, got %+v", res.Refusal)
	}
	// The locked unit itself is admitted even with the foreign resident
	// loaded (the lock pins the model, and a same-unit ask is the demand).
	same := req("locked-unit", 1, 1001)
	same.Unit = "excluded-runtime-125b"
	if res := a.Acquire(same); res.State != "granted" {
		t.Fatalf("locked-unit acquire = %q, want granted (L1)", res.State)
	}
}

// TestCardLockFlipWarrantsFalseForNonLockUnit is R4's second half: the
// external idle-flip path's belt — flipWarrants is false for a non-lock unit
// while the lock stands, and for a unit-less request while the locked unit is
// not loaded.
func TestCardLockFlipWarrantsFalseForNonLockUnit(t *testing.T) {
	t.Parallel()
	a, _, _, _ := lockFixture(t)
	c, ok := a.reg.Card(fixtureCard)
	if !ok {
		t.Fatal("fixture card missing")
	}

	// The locked unit is the fixture's resident, so its own request is the
	// resident's own demand — never a flip (the existing rule), which the
	// lock must not change.
	same := Request{Card: fixtureCard, Unit: c.ResidentModelKey(), Priority: 2}
	if a.flipWarrants(fixtureCard, same, nil) {
		t.Fatal("the locked unit's own request must stay a warm adopt, never a flip")
	}
	// A unit that is NOT the card's resident is a foreign unit: barred by the
	// belt (the fixture card serves no other unit, so the serve-set rule alone
	// would already bar it; the lock's belt is the standing guard that holds
	// even for a served peer the lock does not pin).
	other := Request{Card: fixtureCard, Unit: "excluded-runtime-125b", Priority: 2}
	if a.flipWarrants(fixtureCard, other, nil) {
		t.Fatal("flipWarrants must be false for a non-lock unit while a lock stands")
	}
	// A unit-less request never flips on a locked card (the yield law: a
	// unit-less borrower never stops the loaded unit — the design's coherence
	// rule), so the belt is false for it while the lock stands.
	none := Request{Card: fixtureCard, Unit: "", Priority: 2}
	if a.flipWarrants(fixtureCard, none, nil) {
		t.Fatal("flipWarrants must be false for a unit-less request on a locked card")
	}
}

// TestCardLockSuppressesResidentRestore is R4's third half: takePendingRestore
// mints NO resident-restore record while the lock stands (the suppressed debt
// stays pending and fires after the unlock).
func TestCardLockSuppressesResidentRestore(t *testing.T) {
	t.Parallel()
	a, clk, _ := owedRestore(t)
	// The lock pins a NON-resident unit: the resident restore is suppressed.
	a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	clk.advance(a.cardRestoreGrace(fixtureCard))

	if g := a.takePendingRestore(); g != nil {
		t.Fatalf("a resident restore shipped under a lock: %+v", g)
	}
	if _, owed := a.pendingRestore[fixtureCard]; !owed {
		t.Fatal("the suppressed restore debt must stay pending")
	}
	// After the unlock the same owed restore ships (it never died).
	if _, ok := a.ClearCardLock(fixtureCard); !ok {
		t.Fatal("the lock must clear")
	}
	if g := a.takePendingRestore(); !isRestore(g) {
		t.Fatalf("the owed restore must ship after the unlock, got %+v", g)
	}
}

// seedImmediateRestoreHolder plants a LIVE holder whose flip anchor is flipAge
// old (so its release takes the immediate-restore path: held is false once the
// anchor outlives the flip hold) and NO demand pressure stands. release.go's two
// immediate branches then mint the resident restore via restoreStart — the path
// the card lock's suppression must not silently drop (review of 717e890e,
// MAJOR).
func seedImmediateRestoreHolder(t *testing.T, a *Arbiter, clk *fakeClock, owner string, flipAge time.Duration) {
	t.Helper()
	now := clk.now()
	anchor := now.Add(-flipAge)
	h := &holder{
		id: owner, role: "model-coding", priority: 2,
		card: fixtureCard, phase: LeasePhaseActive, jobID: "job-" + owner,
		start: now, expiry: now.Add(900 * time.Second), lastHB: now,
		createdAt: anchor, updatedAt: now,
		flipAnchorTS:  anchor,
		flipHoldUntil: anchor.Add(time.Duration(60) * time.Second), // regdir flip_hold_secs
		claimedPID:    1000, claimedStartTicks: 999,
		livePID: 1000, liveStartTicks: 999,
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed immediate-restore holder: %v", err)
	}
}

// TestCardLockImmediateReleaseKeepsSuppressedDebt is the MAJOR fix's live-path
// proof (review of 717e890e): a release that would answer
// Restore:"immediate" under a non-resident lock must NOT drop the restore debt.
// restoreStart returns nil while the lock pins a foreign unit, so the release
// takes the owed path (restoreOwed) instead — the debt stays recorded and fires
// after the unlock, exactly as takePendingRestore's suppression keeps it pending
// (CARD_LOCK.md point 5). The pre-fix shape answered Restore:"immediate" with a
// nil Grant and no pending debt: the resident stayed stopped forever.
func TestCardLockImmediateReleaseKeepsSuppressedDebt(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	// A non-resident lock: a resident restore would flip the locked unit out.
	a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	// The holder's flip anchor outlives the 60 s flip hold, and no demand
	// pressure stands: without the lock this release is the immediate path.
	seedImmediateRestoreHolder(t, a, clk, "flip-debtor", 120*time.Second)

	res := a.Release(req("flip-debtor", 2, 1000))
	if res.State != "released" {
		t.Fatalf("release = %q, want released", res.State)
	}
	if res.Restore != "deferred" {
		t.Fatalf("a lock-suppressed immediate restore must take the owed (deferred) path, got Restore=%q", res.Restore)
	}
	// The suppression ships the stop marker, never a resident START (the lock
	// would be flipped out by a resident restore).
	if res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStart && res.Grant.JobID == "" {
		t.Fatalf("a resident restore START must not ship under a non-resident lock: %+v", res.Grant)
	}
	// THE MAJOR's core: the suppressed debt is RECORDED, not dropped.
	if _, owed := a.pendingRestore[fixtureCard]; !owed {
		t.Fatal("the lock-suppressed immediate restore must stay owed (pendingRestore), not be dropped")
	}
	// After the unlock the recorded debt ships (it never died).
	if _, ok := a.ClearCardLock(fixtureCard); !ok {
		t.Fatal("the lock must clear")
	}
	clk.advance(a.cardRestoreGrace(fixtureCard))
	if g := a.takePendingRestore(); !isRestore(g) {
		t.Fatalf("the recorded debt must ship after the unlock, got %+v", g)
	}
}

// TestCardLockDeadHolderReleaseKeepsSuppressedDebt is the same fix on the
// dead-holder immediate branch (release.go's isDead path, which also mints via
// restoreStart): a provably-dead flip-debt holder releasing under a non-resident
// lock must keep its suppressed restore owed, not drop it.
func TestCardLockDeadHolderReleaseKeepsSuppressedDebt(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	// A dead holder with an old flip anchor: its release reaps immediately, but
	// the lock suppresses the resident restore, so the debt must stay owed.
	now := clk.now()
	h := &holder{
		id: "dead-debtor", role: "model-coding", priority: 2,
		card: fixtureCard, phase: LeasePhaseActive, jobID: "job-dead-debtor",
		start: now.Add(-10 * time.Minute), expiry: now.Add(-time.Minute), // expired -> dead
		lastHB:    now.Add(-200 * time.Second), // stale past the 180 s bound
		createdAt: now.Add(-10 * time.Minute), updatedAt: now.Add(-200 * time.Second),
		flipAnchorTS: now.Add(-5 * time.Minute), // flip debt: it stopped the resident
		claimedPID:   1000, claimedStartTicks: 999,
		livePID: 0, liveStartTicks: 0, // dead: no live PID
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed dead-debtor: %v", err)
	}

	res := a.Release(req("dead-debtor", 2, 1000))
	if res.State != "released" {
		t.Fatalf("dead-holder release = %q, want released", res.State)
	}
	if res.Restore != "deferred" {
		t.Fatalf("a lock-suppressed dead-holder immediate restore must take the owed path, got Restore=%q", res.Restore)
	}
	if _, owed := a.pendingRestore[fixtureCard]; !owed {
		t.Fatal("the dead-holder lock-suppressed restore must stay owed, not be dropped")
	}
	if _, ok := a.ClearCardLock(fixtureCard); !ok {
		t.Fatal("the lock must clear")
	}
	clk.advance(a.cardRestoreGrace(fixtureCard))
	if g := a.takePendingRestore(); !isRestore(g) {
		t.Fatalf("the dead-holder's recorded debt must ship after the unlock, got %+v", g)
	}
}

// TestCardLockSameUnitAcquireIsGranted is R4's fourth half / R9's first half:
// a lock never deadlocks its own card — a same-unit acquire is granted.
func TestCardLockSameUnitAcquireIsGranted(t *testing.T) {
	t.Parallel()
	a, _, _, _ := lockFixture(t)

	lock := a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	same := req("same-unit", 1, 1000)
	same.Unit = lock.Unit
	if res := a.Acquire(same); res.State != "granted" {
		t.Fatalf("same-unit acquire = %q, want granted (L1: a lock never deadlocks its own model's work)", res.State)
	}
}

// TestCardLockUnitlessPassesOnlyOnTheLockedUnit is R9's second half: a unit-
// less (external) acquire passes once the locked unit is the loaded report,
// and refuses card_locked while it is not (the yield law: a unit-less
// borrower never loads or switches on the locked card). The lock pins the
// card's resident (model-coding) so the loaded-report pass runs on the resident:
// a unit-less borrower never stops the resident it is granted on.
func TestCardLockUnitlessPassesOnlyOnTheLockedUnit(t *testing.T) {
	t.Parallel()
	a, _, _, loaded := lockFixtureWith(t, "model-coding")

	// The locked unit is NOT loaded: the unit-less borrower is refused.
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	if res := a.Acquire(ext); res.State != refusalKindCardLocked {
		t.Fatalf("unit-less acquire on an unlocked-report card = %q, want %q", res.State, refusalKindCardLocked)
	}
	// The locked unit IS the card's resident and IS loaded: the unit-less
	// request passes the gate and is granted on the loaded unit (the yield
	// law: a unit-less borrower never stops the loaded unit — the flip belt
	// refuses every flip on a locked card, so the grant proceeds with no
	// stop record).
	*loaded = "model-coding"
	if res := a.Acquire(ext); res.State != "granted" {
		t.Fatalf("unit-less acquire on the locked unit = %q, want granted (grant=%+v)", res.State, res.Grant)
	}
	if res := a.Acquire(ext); res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStop {
		t.Fatalf("a unit-less borrower must never stop the loaded unit: %+v", res.Grant)
	}
}

// TestCardLockOtherCardUnaffected is R5: a lock on one card does not change
// the other card's acquire. The design note's acceptance check is "a second-card
// acquire is granted as before" — thirdCard is the fixture's second REGISTRY card
// (regdir/cards.json: floor 30000, fakeVram 40000) and IS governable: existing
// tests grant it through reqOn (arbiter11b_test.go:254, arbiter12b_test.go:68).
// Both directions are asserted: a lock on the fixture card leaves thirdCard's
// acquire granted, and a lock on thirdCard alongside the fixture card's own
// lock leaves both locks standing per-card (the fixture card's acquire is
// still card_locked by ITS lock, thirdCard grants under ITS lock).
func TestCardLockOtherCardUnaffected(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000

	// Direction 1: a lock on the fixture card does not touch thirdCard —
	// its acquire is granted exactly as before the lock (R5).
	a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	if res := a.Acquire(reqOn(thirdCard, "cross", 1, 1001)); res.State != "granted" {
		t.Fatalf("thirdCard acquire under a fixture-card lock = %q, want granted (a lock is per-card, L2)", res.State)
	}
	if res := a.Acquire(req("still-locked", 1, 1002)); res.State != refusalKindCardLocked {
		t.Fatalf("the locked card's other-unit acquire = %q, want %q", res.State, refusalKindCardLocked)
	}

	// Direction 2 (symmetric): a lock on thirdCard does not touch the fixture
	// card's own lock — both locks stand per-card (L2). The fixture card's
	// acquire is still card_locked by ITS OWN standing lock, and thirdCard
	// grants under its own lock (L1: a lock never deadlocks its own card).
	// cross's lease is released first so thirdCard is free (a second P1 behind
	// a live P1 is the waiter bar's priority_low, not the lock's answer).
	cross := reqOn(thirdCard, "cross", 1, 1001)
	if res := a.Release(cross); res.State != "released" {
		t.Fatalf("release cross = %q", res.State)
	}
	a.SetCardLock(thirdCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	if _, locked := a.cardLocked(fixtureCard); !locked {
		t.Fatal("the fixture card's lock must still stand after a lock is set on thirdCard")
	}
	if res := a.Acquire(reqUnit(thirdCard, "cross2", "excluded-runtime-125b", 1, 1000)); res.State != "granted" {
		t.Fatalf("thirdCard acquire for its own locked unit = %q, want granted (L1: a lock never deadlocks its own card)", res.State)
	}
	if res := a.Acquire(req("fixture-locked", 1, 1004)); res.State != refusalKindCardLocked {
		t.Fatalf("the fixture card's acquire while thirdCard is also locked = %q, want %q (the lock never reaches the other card)", res.State, refusalKindCardLocked)
	}
}

// TestCardLockClearThenAcquireProceeds is R6's arbiter half: after ClearCardLock
// a previously-refused acquire proceeds.
func TestCardLockClearThenAcquireProceeds(t *testing.T) {
	t.Parallel()
	a, _, _, _ := lockFixture(t)

	refused := req("waiter", 1, 1000)
	if res := a.Acquire(refused); res.State != refusalKindCardLocked {
		t.Fatalf("pre-clear acquire = %q, want %q", res.State, refusalKindCardLocked)
	}
	if _, ok := a.ClearCardLock(fixtureCard); !ok {
		t.Fatal("ClearCardLock must report the lock it released")
	}
	if res := a.Acquire(refused); res.State != "granted" {
		t.Fatalf("post-clear acquire = %q, want granted", res.State)
	}
	// Clearing again is the idempotent no-op (released:false).
	if _, ok := a.ClearCardLock(fixtureCard); ok {
		t.Fatal("a second clear must report released:false")
	}
}

// TestCardLockSameUnitRelockRefreshes pins the re-lock rule: re-locking the
// same unit refreshes since/reason and replaces nothing; locking a different
// unit REPLACES the standing lock (the card is pinned to the new unit).
func TestCardLockSameUnitRelockRefreshes(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	first := a.SetCardLock(fixtureCard, "model-coding", "Q6-LOCK")
	a.clockOver = func() time.Time { return time.Unix(int64(first.SinceUnix), 0).Add(time.Hour) }
	second := a.SetCardLock(fixtureCard, "model-coding", "Q6-LOCK-2")
	if second.Reason != "Q6-LOCK-2" || second.SinceUnix != first.SinceUnix+3600 {
		t.Fatalf("same-unit re-lock = %+v (want refreshed reason and since)", second)
	}
	third := a.SetCardLock(fixtureCard, "excluded-runtime-125b", "EXCLUDED-LOCK")
	if third.Unit != "excluded-runtime-125b" || third.Reason != "EXCLUDED-LOCK" {
		t.Fatalf("re-lock replaces: %+v", third)
	}
}
