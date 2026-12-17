package arbiter

// A-idle3 (2026-11-25 09:42-09:48 and 11:35-11:39, the card-2 empty about five
// minutes each): personaA's P4 claims on the card-2 were answered `host_lock
// excluded_claim_owed=<the card-1's an excluded runtime claim>`, yet they still stood as the
// card's waiters, and the card-2 slot's P4/P5 jobs were refused
// `higher_priority_waiter` behind them: neither side ran. A claim the host
// itself refuses cannot take the card; it keeps nobody else off it.

import "testing"

// hostOwedToProfile_S: a P1 coder turn holds the fixture card, a an excluded runtime P2 job
// waits for it (the host is owed to that claim), and personaA's P4 render asks the
// third card and is refused by the host.
func hostOwedToProfile_S(t *testing.T) *Arbiter {
	t.Helper()
	a, _, vr := newExcludedPeerArbBandWaits(t, hostBandWaits)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	coder := reqUnit(fixtureCard, "coder", "model-coding", 1, 1000)
	coder.JobID = "coder-1"
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("the coder turn = %q, want granted", res.State)
	}
	excluded_runtime := reqUnit(fixtureCard, "slot-card-1", excludedPeerKey, 2, 1000)
	excluded_runtime.JobID = "excluded_runtime-1"
	if res := a.Acquire(excluded_runtime); res.State == "granted" {
		t.Fatal("an excluded runtime took the card past the coder turn")
	}
	personaA := borrowerOn(thirdCard, externalLease, 4, 1001)
	personaA.JobID = "render-1"
	if res := a.Acquire(personaA); res.State != refusalKindHostLock {
		t.Fatalf("persona-a's P4 render with the host owed to an excluded runtime = %q, want %q", res.State, refusalKindHostLock)
	}
	return a
}

func TestAClaimTheHostRefusesKeepsNoManagedJobOffTheCard(t *testing.T) {
	t.Parallel()
	for _, prio := range []int{4, 5} {
		a := hostOwedToProfile_S(t)
		job := reqUnit(thirdCard, "slot-card-2", "model-coding", prio, 1002)
		job.JobID = "llm-1"
		if res := a.Acquire(job); res.State != "granted" {
			t.Fatalf("a P%d job on the card the host-refused P4 claim waits for = %q, want granted", prio, res.State)
		}
	}
}

// The contrast: a claim the host admits keeps its handoff (the original's
// stronger_waiter_refusal): a weaker managed job does not take the card past it.
func TestAClaimTheHostAdmitsStillBarsWeakerWork(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArbBandWaits(t, hostBandWaits)
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 40000
	other := borrowerOn(thirdCard, "render-other", 2, 1000)
	other.JobID = "other-1"
	if res := a.Acquire(other); res.State != "granted" {
		t.Fatalf("the other render = %q", res.State)
	}
	personaA := borrowerOn(thirdCard, externalLease, 4, 1001)
	personaA.JobID = "render-1"
	if res := a.Acquire(personaA); res.State == "granted" {
		t.Fatal("persona-a took a held card")
	}
	if res := a.Release(Request{Owner: other.Owner}); res.State != "released" {
		t.Fatalf("release = %q", res.State)
	}
	job := reqUnit(thirdCard, "slot-card-2", "model-coding", 5, 1002)
	job.JobID = "llm-5"
	if res := a.Acquire(job); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P5 job past persona-a's admitted P4 claim = %q, want %q", res.State, refusalKindHigherPriorityWaiter)
	}
}
