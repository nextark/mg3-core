package arbiter

// resident_flip_test.go — the resident flip's turn-taking (the ported
// behavior of the retired arbiter's acquire: stop the resident, tell the
// requester "go for it"; gpu_arbiter arbiter.py `stop_q6_and_prove_free` /
// `_stop_resident` is the original). One concern: the flip family's flow and
// its gates.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// borrower builds the EXTERNAL BORROWER shape: the retired handler.py borrower
// surface (personaA's legacy dialect) NEVER names a unit — the unnamed demand
// takes the full cold-swap/flip path (the disclosed `unit` rides only the
// execution plane's own runtime lanes).
func borrower(owner string, prio, pid int) Request {
	r := req(owner, prio, pid)
	r.Unit = ""
	return r
}

// TestResidentFlipStopsTheResidentAndGrants is the positive path: an ARMED
// resident holding the card below the floor is stopped by the flip — the
// first acquire ships the stop decision (the gateway forwards it) with the
// instructed retry; the retry's grant over a now-clean card carries
// stopped_units so the release restores the resident.
func TestResidentFlipStopsTheResidentAndGrants(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)   // the resident loaded under a grant family
	vr.free[fixtureCard] = 20000 // below the 30000 card floor: the resident holds it

	res := a.Acquire(borrower("persona-a", 2, 1000))
	if res.State != "busy" {
		t.Fatalf("the flip's first step must answer busy (the instructed retry), got %q", res.State)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the flip must ship the resident's stop decision on the result, got %+v", res.Grant)
	}
	if res.RetryAfter != flipStopRetry {
		t.Fatalf("the flip's retry hint = %v, want %v", res.RetryAfter, flipStopRetry)
	}
	if a.residentArmed(fixtureCard) {
		t.Fatalf("the flip must disarm the resident once its stop is shipped")
	}

	// The teardown lands: the card is clean above the floor. The owner's
	// retry is the flip's grant — it carries stopped_units for the restore.
	vr.free[fixtureCard] = 31000
	res = a.Acquire(borrower("persona-a", 2, 1000))
	if res.State != "granted" {
		t.Fatalf("the flip's retry must grant over a clean card, got %q (%+v)", res.State, res.Refusal)
	}
	if len(res.StoppedUnits) != 1 || res.StoppedUnits[0] != "model-coding" {
		t.Fatalf("the flip's grant must carry the resident in stopped_units, got %v", res.StoppedUnits)
	}
}

// TestResidentFlipRespectsTheFlipHold is the INV-arbiter-5 grant-side gate:
// inside the flip-hold window the arbiter answers the instructed busy — with
// NO stop record — exactly while same-card resident work waits and the
// requester does not strictly outrank it (the original arbiter.py:997-1014;
// arbiter.md's refusal table: `deferred (flip_hysteresis)` = "recent flip with
// pending same-card resident demand"). NEG: idle weights alone do not block a
// live borrower (the original config.py comment), and the requester's own claim
// is not other resident work.
func TestResidentFlipRespectsTheFlipHold(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	a.flips[fixtureCard] = &flipTracker{anchorTS: a.now(), holdSecs: 600}

	// NEG (no demand): an idle resident does not block a live borrower.
	res := a.Acquire(borrower("persona-a", 2, 1000))
	if res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("idle weights must not block a live borrower (the flip proceeds), got %q grant=%+v", res.State, res.Grant)
	}

	// POS: with same-card resident work waiting inside the window the flip is
	// the instructed busy and ships NO stop. The waiting work is not a coder
	// turn: an equal coder turn is the waiter bar's, which runs before the
	// load gate and answers first (below).
	// The resident work is an equal claim that wins the tie: one past the
	// starvation bound. An equal job with no session that has not waited the
	// bound yields to the external claim and bars nothing (flipback_test.go).
	a2, clk2 := newArbWithBandWaits(t, r2BandWaits)
	vr2 := a2.vram.(*fakeVram)
	a2.SetCoderTurnReporter(func(string) bool { return false })
	a2.armResident(fixtureCard)
	vr2.free[fixtureCard] = 20000
	a2.flips[fixtureCard] = &flipTracker{anchorTS: clk2.now(), holdSecs: 600}
	if err := a2.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:resident:job-1", OwnerID: "resident", ClientID: "resident",
		JobID: "job-1", Unit: "model-coding", Priority: 2, CreatedAt: clk2.now().Add(-1800 * time.Second), WaitStart: clk2.now(),
	}); err != nil {
		t.Fatalf("seed resident claim: %v", err)
	}
	res = a2.Acquire(borrower("persona-a", 2, 1000))
	if res.State != "busy" || res.Grant != nil {
		t.Fatalf("with same-card resident work waiting the flip hold must answer busy with no stop record, got %q grant=%+v", res.State, res.Grant)
	}
	if res.RetryAfter <= 0 {
		t.Fatalf("the flip hold must carry the instructed retry, got %v", res.RetryAfter)
	}

	// The same waiting work as a CODER turn never reaches the hold: the bar
	// refuses the equal external request first ("coder always wins"), and
	// ships no stop either.
	a4, clk4, _, vr4, _ := newArb(t, false)
	a4.armResident(fixtureCard)
	vr4.free[fixtureCard] = 20000
	a4.flips[fixtureCard] = &flipTracker{anchorTS: clk4.now(), holdSecs: 600}
	if err := a4.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:resident:job-1", OwnerID: "resident", ClientID: "resident",
		JobID: "job-1", Unit: "model-coding", Priority: 2, CreatedAt: clk4.now(), WaitStart: clk4.now(),
	}); err != nil {
		t.Fatalf("seed coder claim: %v", err)
	}
	if res := a4.Acquire(borrower("persona-a", 2, 1000)); res.State != refusalKindHigherPriorityWaiter || res.Grant != nil {
		t.Fatalf("an equal external request behind a waiting coder turn = %q grant=%+v, want %q with no stop", res.State, res.Grant, refusalKindHigherPriorityWaiter)
	}

	// NEG: the requester's own claim is not other resident work — it does not
	// bar its own flip.
	a3, _, _, vr3, _ := newArb(t, false)
	a3.armResident(fixtureCard)
	vr3.free[fixtureCard] = 20000
	a3.flips[fixtureCard] = &flipTracker{anchorTS: a3.now(), holdSecs: 600}
	if err := a3.store.insertClaim(fixtureCard, waitClaim{
		ClaimID: "c:persona-a:job-9", OwnerID: "persona-a", ClientID: "persona-a",
		JobID: "job-9", Priority: 2, CreatedAt: a3.now(), WaitStart: a3.now(),
	}); err != nil {
		t.Fatalf("seed own claim: %v", err)
	}
	if res := a3.Acquire(borrower("persona-a", 2, 1000)); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the requester's own claim must not bar its flip, got %q grant=%+v", res.State, res.Grant)
	}
}

// TestResidentFlipIsNeverStolenFromItsOwner is the family gate: the pending
// flip belongs to the owner whose stop shipped. A WEAKER owner never takes the
// card that was emptied for it (2026-11-10 04:47:53: a P2 job took the card-2
// five seconds after it was flipped for a P1 render); a stronger owner's clean
// grant is an ordinary grant (no stopped_units), and the pending state ends.
func TestResidentFlipIsNeverStolenFromItsOwner(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	if res := a.Acquire(borrower("persona-a", 2, 1000)); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the flip must ship the stop, got %q", res.State)
	}

	vr.free[fixtureCard] = 31000
	if res := a.Acquire(req("persona-m", 5, 1000)); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a weaker owner on the card emptied for the flip = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
	res := a.Acquire(req("root", 1, 1000))
	if res.State != "granted" {
		t.Fatalf("a stronger owner's clean-card grant must proceed, got %q", res.State)
	}
	if len(res.StoppedUnits) != 0 {
		t.Fatalf("an ordinary grant must not steal the flip's stopped_units, got %v", res.StoppedUnits)
	}
	if res := a.Acquire(borrower("persona-a", 2, 1001)); res.State == "granted" && len(res.StoppedUnits) != 0 {
		t.Fatalf("the consumed flip must not re-apply to later grants")
	}
}

// TestUnmanagedHogIsFencedNotFlipped is the INV-arbiter-6 contrast: below
// the floor with NO armed resident is an unmanaged hog — fenced, never
// flipped (the flip engages only against the arbiter's own resident).
func TestUnmanagedHogIsFencedNotFlipped(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 20000 // below the floor, resident NOT armed
	if res := a.Acquire(borrower("persona-a", 2, 1000)); res.State != refusalKindInsufficientVRAM {
		t.Fatalf("an unmanaged hog must fence with insufficient_vram, got %q", res.State)
	}
}

// TestWarmResidentIsAdoptedNotFlipped is the WARM ADOPT (the ported
// resident.py:43-44 / arbiter.py:868-873 rule: "residency itself is not
// activity"): a demand naming the card's OWN loaded resident runs ON it —
// granted with no VRAM floor, no flip, and nothing stopped.
func TestWarmResidentIsAdoptedNotFlipped(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)   // the resident is loaded
	vr.free[fixtureCard] = 20000 // below the floor: the resident holds it

	res := a.Acquire(req("lane", 2, 1000)) // names the resident unit (model-coding)
	if res.State != "granted" {
		t.Fatalf("the warm adopt must grant, got %q (%+v)", res.State, res.Refusal)
	}
	if len(res.StoppedUnits) != 0 {
		t.Fatalf("the warm adopt must stop nothing, got %v", res.StoppedUnits)
	}
	if res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStop {
		t.Fatalf("the warm adopt must mint no stop decision, got %+v", res.Grant)
	}
	if !a.residentArmed(fixtureCard) {
		t.Fatalf("the warm adopt must leave the resident armed (loaded)")
	}
}

// TestWarmAdoptRequiresTheOwnResidentUnit is the NEG: a demand naming ANOTHER
// runtime that needs its own lease is a peer swap, never an adopt — it takes
// the flip path unchanged. (A runtime its slot swaps in under the lane's grant
// reads as the lane's resident: TestALaneRuntimeReadsAsTheLanesResident.)
func TestWarmAdoptRequiresTheOwnResidentUnit(t *testing.T) {
	a, _, _, vr, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000

	other := req("peer", 2, 1000)
	other.Unit = "excluded-runtime-125b"
	res := a.Acquire(other)
	if res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("a demand naming another runtime must take the flip path, got %q grant=%+v", res.State, res.Grant)
	}
}

// TestNamedDemandOnAColdCardTakesTheLoadGate is the NEG: naming the resident
// unit adopts only a LOADED resident — on a cold card the demand takes the
// load gate (INV-arbiter-6's floor) exactly like any other.
func TestNamedDemandOnAColdCardTakesTheLoadGate(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[fixtureCard] = 20000 // below the floor, resident NOT loaded
	if res := a.Acquire(req("lane", 2, 1000)); res.State != refusalKindInsufficientVRAM {
		t.Fatalf("a named demand on a cold card must take the load gate, got %q", res.State)
	}
}

// TestWarmAdoptNeverConsumesAFlipFamily is the family isolation: the adopt's
// grant is an ordinary grant — a pending flip's stopped_units stay with their
// borrower's family.
func TestWarmAdoptNeverConsumesAFlipFamily(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	if res := a.Acquire(borrower("persona-a", 2, 1000)); res.State != "busy" || res.Grant == nil {
		t.Fatalf("the flip must ship the stop, got %q", res.State)
	}
	// The flip's stop is in flight; the resident lane re-acquires its own
	// warm resident (the teardown has not landed yet — armed state aside, the
	// demand names the resident unit and the report still shows it loaded
	// until the stop completes; here the arm was cleared by the flip, so the
	// adopt does not fire and this asserts the family is untouched by an
	// ordinary clean grant instead).
	vr.free[fixtureCard] = 31000
	res := a.Acquire(req("lane", 2, 1001))
	if res.State != "granted" {
		t.Fatalf("the lane's own re-acquire must grant, got %q", res.State)
	}
	if len(res.StoppedUnits) != 0 {
		t.Fatalf("a non-family grant must not consume the flip's stopped_units, got %v", res.StoppedUnits)
	}
}
