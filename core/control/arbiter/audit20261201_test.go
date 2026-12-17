package arbiter

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// The retry hint of an answer that leaves a waiting claim falls inside the
// claim's life (docs/contracts/arbiter.md "The retry hint and the claim's
// life"), whatever the card's idle-flip threshold is: a requester that obeys
// the hint must find its claim standing.
func TestTheRetryHintStaysInsideTheClaimsLife(t *testing.T) {
	t.Parallel()
	a, clk := newArbAt(t, `,"managed_idle_flip_secs": 3600`, newClock().now())
	a.armResident(fixtureCard)
	if res := a.Acquire(req("slot-a", 2, 1000)); res.State != "granted" {
		t.Fatalf("holder = %q", res.State)
	}
	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 2, 1001))
	life := a.claimFresh(fixtureCard)
	if res.State == "granted" || res.RetryAfter <= 0 || res.RetryAfter >= life {
		t.Fatalf("refusal %q hints %v; want a hint inside the claim's life %v", res.State, res.RetryAfter, life)
	}
	clk.advance(res.RetryAfter)
	standing, err := a.store.waitClaimsView(fixtureCard, clk.now(), life)
	if err != nil || len(standing) != 1 {
		t.Fatalf("claims standing when the hint says ask again: %d (%v), want the requester's own", len(standing), err)
	}
}

// A waiting claim that lapses on a card nobody asks for is ended by the
// reaper sweep: its purge is the reported end of its hold (the wake that
// lifts the queue's entry hold on the card).
func TestALapsedClaimIsEndedByTheSweepWithNoTraffic(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.armResident(fixtureCard)
	var ended atomic.Int32
	a.SetHoldEnded(func(string) { ended.Add(1) })
	holder := req("slot-a", 3, 1000)
	if res := a.Acquire(holder); res.State != "granted" {
		t.Fatalf("holder %q", res.State)
	}
	a.Acquire(borrower("gpu-persona-a-0123456789ab", 2, 1001)) // its claim stands
	if res := a.Release(holder); res.State != "released" {
		t.Fatalf("release %+v", res)
	}
	clk.advance(a.claimFresh(fixtureCard) + time.Second) // the claim lapses; nobody asks for the card
	before := ended.Load()
	a.ReapSweep()
	if ended.Load() == before {
		t.Fatal("the sweep ended no hold for the lapsed claim: the queue's entry hold stands until somebody asks for the card")
	}
	standing, err := a.store.waitClaimsView(fixtureCard, clk.now(), 0)
	if err != nil || len(standing) != 0 {
		t.Fatalf("claim rows after the sweep: %d (%v), want the lapsed one purged", len(standing), err)
	}
}

// releaseUnderAClaim: a managed job that swapped its lane peer in releases
// the card while an external claim waits on it.
func releaseUnderAClaim(t *testing.T, coder bool, withNext bool) Result {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return coder })
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	slot := req("slot-a", 3, 1000)
	if res := a.Acquire(slot); res.State != "granted" {
		t.Fatalf("slot grant = %q %+v", res.State, res.Refusal)
	}
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })
	clk.advance(5 * time.Second)
	if withNext {
		res, why := a.ReleaseWithNext(slot, NextClaim{Owner: "gpu-persona-a-0123456789ab", Priority: 3, JobID: "next-job"})
		if why != "" {
			t.Fatalf("the next claim was not recorded: %s", why)
		}
		return res
	}
	if res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 3, 1001)); res.State == "granted" {
		t.Fatal("fixture: the external claim waits behind the running managed job")
	}
	clk.advance(5 * time.Second)
	return a.Release(slot)
}

// An owed restore START waits while a claim waits for the card (PLAN D11/F9):
// the waiter is about to take it, and a resident load shipped now is stopped
// half way by the waiter's flip. This holds for a batch leaver's release (the
// leaver mark skips the flip-hold defer), for an interactive one, and for a
// release that names its own next job.
func TestAReleaseStartsNoRestoreWhileAClaimWaits(t *testing.T) {
	t.Parallel()
	for name, res := range map[string]Result{
		"a batch leaver":                  releaseUnderAClaim(t, false, false),
		"an interactive turn":             releaseUnderAClaim(t, true, false),
		"a release naming its next claim": releaseUnderAClaim(t, false, true),
	} {
		if res.State != "released" {
			t.Errorf("%s: release = %q", name, res.State)
		}
		if res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStart {
			t.Errorf("%s: the release shipped the resident's restore start under a waiting claim (restore=%q)", name, res.Restore)
		}
		if res.Restore != "deferred" {
			t.Errorf("%s: restore = %q, want deferred (owed until the card is free and unclaimed)", name, res.Restore)
		}
	}
}

// An owner row the store cannot read is not observed work: the holder's idle
// clock keeps running. It used to be cleared, so a store error put off the
// abandoned-idle reap.
func TestAnUnreadableOwnerRowIsNotActivity(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("slot-a", 3, 1000)); res.State != "granted" {
		t.Fatalf("holder: %q", res.State)
	}
	a.idleSince = map[string]time.Time{"slot-a": clk.now()}
	a.noteWorkActivity("slot-a") // a readable managed row: work clears the clock
	if _, idle := a.idleSince["slot-a"]; idle {
		t.Fatal("fixture: observed work on a managed row left the idle clock running")
	}
	a.idleSince["slot-a"] = clk.now()
	if err := a.store.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	a.noteWorkActivity("slot-a")
	if _, idle := a.idleSince["slot-a"]; !idle {
		t.Fatal("an unreadable owner row cleared the idle clock: a store error reads as work")
	}
}
