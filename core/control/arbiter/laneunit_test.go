package arbiter

// laneunit_test.go: an acquire names the runtime its job loads (CO-18c, Persona-m's
// window 2026-11-13 13:28:49). A `card-a-q6` job acquired naming the lane's
// `card-a-q5`, the host-lock spare admitted it beside an excluded runtime, and its swap
// emptied the card-1 for the rest of the lease. Named truly, the spare refuses
// it; off the lock, the card's turn-taking still reads a runtime its slot swaps
// in itself as the lane's resident (laneUnit), as it did when the lane was named.

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

const laneSwapRuntime = "model-coding-4" // a runtime the third card's slot swaps in itself

func TestAJobForAnotherRuntimeIsNotSparedBesideTheExclusion(t *testing.T) {
	t.Parallel()
	a, clk := withPeerHoldingTheLock(t, map[string]string{
		fixtureCard: excludedPeerKey, thirdCard: otherResident})

	swap := reqUnit(thirdCard, "slot", laneSwapRuntime, 4, 1001)
	swap.JobID = "q6-check"
	res := a.Acquire(swap)
	if res.State != refusalKindHostLock || res.Grant != nil {
		t.Fatalf("a job naming a runtime the card has not loaded = %q grant=%+v, want %q and no decision",
			res.State, res.Grant, refusalKindHostLock)
	}

	own := reqUnit(thirdCard, "slot", otherResident, 4, 1001)
	own.JobID = "q5-turn"
	res = a.Acquire(own)
	if res.State != "granted" {
		t.Fatalf("the slot's job on the loaded runtime = %q, want granted beside the exclusion", res.State)
	}
	ridesTheLoadedRuntime(t, "the slot's job on the loaded runtime", res.Grant)
	if a.hostLockHolder(clk.now()) != "peer" {
		t.Fatal("the exclusion must still hold the lock")
	}
}

func TestALaneRuntimeReadsAsTheLanesResident(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(thirdCard)
	vr.free[thirdCard] = 20000 // below the floor: the loaded resident holds it

	// Off the lock, a job for a runtime its slot swaps in itself is granted on
	// the lane's loaded resident, stopping nothing: the slot's swap does the
	// rest under the grant (INV-execution-8), as when the acquire named the lane.
	res := a.Acquire(reqUnit(thirdCard, "slot", laneSwapRuntime, 4, 1001))
	if res.State != "granted" {
		t.Fatalf("the lane's swap job = %q, want granted on the warm resident", res.State)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart || len(res.StoppedUnits) != 0 {
		t.Fatalf("the lane's swap job must stop nothing, got grant=%+v stopped=%v", res.Grant, res.StoppedUnits)
	}
	row, ok, err := a.store.ownerState("slot")
	if err != nil || !ok || row.role != laneSwapRuntime {
		t.Fatalf("the row must record the runtime the job loads, got %+v ok=%v err=%v", row, ok, err)
	}
}
