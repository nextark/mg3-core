package arbiter

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// owedRestore leaves the fixture card free with a restore owed, the way a
// borrower's lease end leaves it.
func owedRestore(t *testing.T) (*Arbiter, *fakeClock, *fakeVram) {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	borrower := req("gpu-persona-a-a", 2, 1000)
	borrower.Unit = ""
	if res := a.Acquire(borrower); res.State != "granted" {
		t.Fatalf("borrower acquire = %q", res.State)
	}
	if res := a.Release(borrower); res.State != "released" {
		t.Fatalf("borrower release = %q", res.State)
	}
	// The borrower's flip stopped the resident; its restore is owed.
	a.disarmResident(fixtureCard)
	a.notePendingRestore(fixtureCard, "gpu-persona-a-a", clk.now().Add(-time.Minute))
	return a, clk, vr
}

func isRestore(g *wire.RuntimeGrant) bool {
	return g != nil && g.Decision == wire.RuntimeDecisionStart && g.JobID == ""
}

// TestOwedRestoreWaitsTheGraceThenShips pins the 2026-11-06 ruling: a freed
// card does not restore its resident inside the grace (a borrower between its
// own jobs comes back within it), and does once the grace has passed.
func TestOwedRestoreWaitsTheGraceThenShips(t *testing.T) {
	t.Parallel()
	a, clk, _ := owedRestore(t)
	grace := a.cardRestoreGrace(fixtureCard)
	clk.advance(grace - time.Second)
	if g := a.takePendingRestore(); g != nil {
		t.Fatalf("a restore shipped inside the grace: %+v", g)
	}
	clk.advance(time.Second)
	if g := a.takePendingRestore(); !isRestore(g) {
		t.Fatalf("the owed restore must ship once the grace has passed, got %+v", g)
	}
}

// TestBorrowerBackInsideTheGraceTakesTheCardWithNoStop is the loss the grace
// removes: the borrower's next job finds the card free, nothing loads and
// nothing is stopped for it.
func TestBorrowerBackInsideTheGraceTakesTheCardWithNoStop(t *testing.T) {
	t.Parallel()
	a, clk, _ := owedRestore(t)
	clk.advance(10 * time.Second)
	if gs := a.ReapSweep(); len(gs) != 0 {
		t.Fatalf("the reaper shipped a restore inside the grace: %+v", gs)
	}
	next := req("gpu-persona-a-b", 2, 1001)
	next.Unit = ""
	res := a.Acquire(next)
	if res.State != "granted" {
		t.Fatalf("the returning borrower must take the free card, got %q", res.State)
	}
	if res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStop {
		t.Fatalf("no resident was loaded, so nothing may be stopped: %+v", res.Grant)
	}
	if _, owed := a.pendingRestore[fixtureCard]; owed {
		t.Fatal("the new lease owes the restore at its own release")
	}
}

// TestRealDemandNeverWaitsOnTheGrace: managed work inside the grace is granted
// at once; the grace only delays the speculative restore.
func TestRealDemandNeverWaitsOnTheGrace(t *testing.T) {
	t.Parallel()
	a, clk, _ := owedRestore(t)
	clk.advance(time.Second)
	if res := a.Acquire(req("coder", 2, 1001)); res.State != "granted" {
		t.Fatalf("managed demand inside the grace = %q, want granted", res.State)
	}
}

// TestRestoreStaysOwedWhileTheBorrowersProcessHoldsVRAM: the lease ended but
// the borrower's process kept its VRAM; a resident started under it never
// reaches ready (live 2026-11-06, up to 299 s), so the restore waits for the
// floor, and an unreadable probe proves nothing.
func TestRestoreStaysOwedWhileTheBorrowersProcessHoldsVRAM(t *testing.T) {
	t.Parallel()
	a, clk, vr := owedRestore(t)
	clk.advance(a.cardRestoreGrace(fixtureCard))
	vr.free[fixtureCard] = a.floorFor(fixtureCard) - 1
	if g := a.takePendingRestore(); g != nil {
		t.Fatalf("a restore shipped below the VRAM floor: %+v", g)
	}
	vr.free[fixtureCard] = a.floorFor(fixtureCard)
	vr.unreadable = true
	if g := a.takePendingRestore(); g != nil {
		t.Fatalf("a restore shipped on an unreadable probe: %+v", g)
	}
	vr.unreadable = false
	if g := a.takePendingRestore(); !isRestore(g) {
		t.Fatalf("the restore must ship once the floor is free, got %+v", g)
	}
}
