package arbiter

// The host-lock spare and the grant agree (arbiter TODO 2026-11-13, "the card-1
// stood empty with a priority-1 job queued while an excluded runtime ran on the card-2"): the
// spare passes a request naming the runtime its card has loaded, and that
// grant must then run on it. With a lane peer loaded (card-a-q6 on the card-1,
// 17:01:49) a job for that peer was spared, and the grant answered with the
// flip: a stop of the card's loaded runtime, the very one the job wanted.
// Nothing loads beside the lock, so the card then stood empty to the lease's
// end (17:06:42 to 17:15:19, a P1 `card-a-q5` job queued behind it).

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// loadedPeerCard is the third card with its lane peer (laneSwapRuntime)
// loaded over the configured resident's VRAM, optionally beside the excluded
// peer's host lock on the fixture card.
func loadedPeerCard(t *testing.T, lock bool) *Arbiter {
	t.Helper()
	loaded := map[string]string{thirdCard: laneSwapRuntime}
	var a *Arbiter
	if lock {
		loaded[fixtureCard] = excludedPeerKey
		a, _ = withPeerHoldingTheLock(t, loaded)
	} else {
		a, _, _ = newExcludedPeerArb(t)
		a.SetLoadedRuntimeReporter(func(card string) string { return loaded[card] })
	}
	a.SetResidencyReporter(func(card string) bool { return loaded[card] != "" })
	a.vram.(*fakeVram).free[thirdCard] = 20000 // below the floor: the peer holds it
	return a
}

func TestAJobForTheLoadedPeerRidesIt(t *testing.T) {
	t.Parallel()
	for name, lock := range map[string]bool{"beside the exclusion": true, "off the lock": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := loadedPeerCard(t, lock)
			req := reqUnit(thirdCard, "slot", laneSwapRuntime, 4, 1001)
			if lock && !a.hostLockSpares(thirdCard, laneSwapRuntime, a.now()) {
				t.Fatal("the spare must pass a job for the loaded runtime")
			}
			res := a.Acquire(req)
			if res.State != "granted" || len(res.StoppedUnits) != 0 ||
				(res.Grant != nil && (res.Grant.Decision == wire.RuntimeDecisionStop || res.Grant.Decision == wire.RuntimeDecisionSwitch)) {
				t.Fatalf("a job for the loaded %s = %q grant=%+v stopped=%v refusal=%+v, want granted on it, nothing stopped",
					laneSwapRuntime, res.State, res.Grant, res.StoppedUnits, res.Refusal)
			}
		})
	}
}

// The other direction is unchanged: a job for the lane's resident while the
// peer is loaded is a swap. Beside the exclusion it waits (nothing loads
// beside the lock); off the lock it is the swap-to-resident flip.
func TestAJobForTheResidentOverALoadedPeerIsStillASwap(t *testing.T) {
	t.Parallel()
	a := loadedPeerCard(t, true)
	if res := a.Acquire(reqUnit(thirdCard, "slot", otherResident, 1, 1001)); res.State != refusalKindHostLock || res.Grant != nil {
		t.Fatalf("the resident's P1 beside the exclusion = %q grant=%+v, want %q and no decision", res.State, res.Grant, refusalKindHostLock)
	}
	// At the exclusion's next job boundary the waiting P1 is owed the host
	// (the row's second question, 11-13 17:12:40).
	next := Request{Card: fixtureCard, Owner: "peer", TTLSeconds: 900, OwnerPID: 1000, JobID: "excluded_runtime-job-2", Priority: 2}
	if res := a.Renew(next); !res.Yielded || res.YieldReason != "host_ram_priority" || res.YieldPriority != 1 {
		t.Fatalf("the exclusion's boundary under a waiting P1 = %+v, want the host_ram_priority yield", res)
	}
	a = loadedPeerCard(t, false)
	res := a.Acquire(reqUnit(thirdCard, "slot", otherResident, 1, 1001))
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the resident's P1 off the lock = %q grant=%+v, want the peer's stop", res.State, res.Grant)
	}
}
