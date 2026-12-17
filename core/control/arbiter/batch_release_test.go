package arbiter

// Batch release (docs/BATCH_RELEASE_PLAN.md, operator ruling 2026-11-26): "for
// non-coding and non-chat p1 we know when the batch is done, so there is no
// reason to hold the card warm for a following job." A request is INTERACTIVE
// only if it is the operator's coding (an OpenCode session) or chat; everything
// else (personaA, persona-m, persona-th, personaK, root, persona-i, the panels, persona-p,
// renders) is BATCH. Batch work earns no warm hold: when it ends, the card goes
// to the best waiter at once, by the existing priority and band order.
//
// These tests pin that behavior. The flip family is engaged the way the
// loaded-peer tests engage it: the card has a swappable peer ("peer.model")
// LOADED, so a managed demand naming the configured resident (model-coding) does
// not warm-adopt — it is the swap-to-resident flip, and the flip gate consults
// the cool-off and the batch more-gap. The holder is a live lease row that has
// been released (retained) or dead-reaped; the flip's stopUnit then reads the
// loaded peer, and the cool-off's hot-model evidence is what a batch job must
// no longer arm. The cool-off blocks a STRICTLY WEAKER band
// (higherPriority(band, waiter)), so the batch holder runs at a stronger band
// (P1/P3/P4) than the waiter it must no longer hold (P2/P5).
//
// Recorded pre-change (the operator's baseline run, 81b77704 semantics):
// TestBatchJobLeavesNoCoolOff, TestUnattributedActivityIsBatch,
// TestBatchMoreHoldsAtMostGap, TestBatchMoreNeverOutranksAStrongerWaiter and
// TestBatchReleaseReplay all fail (the flip cool-off or the missing more-gap
// stands for batch activity); TestInteractiveTurnStillCoolsOff is the guard
// pin (R5: the interactive hold stays).

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// batchHotCard is hotCard for a BATCH P1 job (no session), plus the loaded-peer
// reporters: the holder's P1 turn ran on the resident; after its release the
// card is reported to hold the peer, so a resident demand engages the flip.
func batchHotCard(t *testing.T) (*Arbiter, *fakeClock) {
	t.Helper()
	a, clk := hotCard(t, func(string) bool { return false })
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })
	return a, clk
}

// interactiveHotCard is the same card for an INTERACTIVE P1 job (the operator's
// coder turn, job-slot-p1).
func interactiveHotCard(t *testing.T) (*Arbiter, *fakeClock) {
	t.Helper()
	a, clk := hotCard(t, func(job string) bool { return job == "job-slot-p1" })
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })
	return a, clk
}

// TestBatchJobLeavesNoCoolOff (R2): a BATCH job on the resident ends, and a
// managed flip for the resident ships on the next pass, not after the 120 s
// flip cool-off. The batch job earns no warm hold.
func TestBatchJobLeavesNoCoolOff(t *testing.T) {
	t.Parallel()
	a, clk := batchHotCard(t)
	clk.advance(5 * time.Second)

	res := a.Acquire(reqOn(fixtureCard, "gpu-peer", 2, 1001))
	if res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the P2 flip after a BATCH P1 = %q %q, want the flip at once (batch earns no cool-off)", res.State, res.Refusal.Message)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P2 flip after a BATCH P1 = %q refusal=%+v grant=%+v, want the resident's stop", res.State, res.Refusal, res.Grant)
	}
}

// TestInteractiveTurnStillCoolsOff (R5/O26): the SAME sequence with an
// OpenCode-session job (interactive) keeps the flip cool-off standing — the
// hold protects his coding session's next turn. The batch change must not
// remove the interactive hold. (A guard pin: passes both sides.)
func TestInteractiveTurnStillCoolsOff(t *testing.T) {
	t.Parallel()
	a, clk := interactiveHotCard(t)
	clk.advance(5 * time.Second)

	res := a.Acquire(reqOn(fixtureCard, "gpu-peer", 2, 1001))
	if res.State != "busy" || res.Grant != nil || res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the P2 flip inside an INTERACTIVE P1's cool-off = %q refusal=%+v grant=%+v, want the cool-off busy", res.State, res.Refusal, res.Grant)
	}
	// Past the cool-off the claim takes the card: the flip ships.
	clk.advance(a.cardFlipCooloff(fixtureCard))
	if res := a.Acquire(reqOn(fixtureCard, "gpu-peer", 2, 1001)); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P2 past the interactive cool-off = %q refusal=%+v, want the resident's stop", res.State, res.Refusal)
	}
}

// TestUnattributedActivityIsBatch (the managedGrace default, plan item 2): a
// lease that names no job (a park) is UNATTRIBUTED, and unknown is BATCH, not
// coder — it earns no warm hold. Until the fix `managedGrace` returned true
// for an empty job id, so an unattributed park's activity held the card like
// his coding session.
func TestUnattributedActivityIsBatch(t *testing.T) {
	t.Parallel()
	a, clk, liv, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)

	park := req("slot-park", 1, 1000)
	park.JobID = "" // a park names no job: unattributed
	if res := a.Acquire(park); res.State != "granted" {
		t.Fatalf("the park = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	clk.advance(5 * time.Second)
	liv.markGone(1000) // the park's owner died: the release dead-reaps the row
	if res := a.Release(park); res.State != "released" {
		t.Fatalf("release the park = %+v", res)
	}
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })

	res := a.Acquire(reqOn(fixtureCard, "gpu-peer", 2, 1001))
	if res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the P2 flip after an UNATTRIBUTED (park) P1 = %q %q, want no cool-off (unknown is batch)", res.State, res.Refusal.Message)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P2 flip after an UNATTRIBUTED P1 = %q refusal=%+v grant=%+v, want the resident's stop at once", res.State, res.Refusal, res.Grant)
	}
}

// TestBatchMoreHoldsAtMostGap (R3): a batch that says more: true keeps its
// model for AT MOST the card's batch_gap_secs against a WEAKER waiter, then the
// waiter is granted. The release ARMS the hold from the job's own hint (no
// test seam): a more:true release notes it, a non-more release clears it.
func TestBatchMoreHoldsAtMostGap(t *testing.T) {
	t.Parallel()
	a, clk, liv, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)

	// A batch P3 that says more: true: its next call (also P3) is coming, so
	// the model stays for the card's batch gap.
	p3 := req("slot-more", 3, 1000)
	p3.Batch = BatchHint{ID: "batch-slot-more", More: true}
	if res := a.Acquire(p3); res.State != "granted" {
		t.Fatalf("the more P3 on the resident = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	clk.advance(5 * time.Second)
	liv.markGone(1000)
	if res := a.Release(p3); res.State != "released" {
		t.Fatalf("release the more P3 = %+v", res)
	}
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })
	// The dead-reap release restores immediately and clears the flip anchor, so
	// no restore grace stands; the gap runs from the release moment.
	gap := a.cardBatchGap(fixtureCard)

	// Inside the gap the WEAKER waiter still waits (the model stays warm for
	// the batch's next call) ...
	clk.advance(gap - 60*time.Second)
	weak := a.Acquire(reqOn(fixtureCard, "gpu-weak", 5, 1002))
	if weak.Grant != nil || weak.Refusal == nil || !strings.HasPrefix(weak.Refusal.Message, "batch") {
		t.Fatalf("the P5 flip inside a batch's more-gap = %q refusal=%+v, want it held for the gap", weak.State, weak.Refusal)
	}
	// ... and past the gap the weaker waiter is granted.
	clk.advance(60 * time.Second)
	if res := a.Acquire(reqOn(fixtureCard, "gpu-weak", 5, 1002)); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P5 flip past the batch more-gap = %q refusal=%+v, want the resident's stop", res.State, res.Refusal)
	}
}

// TestBatchMoreNeverOutranksAStrongerWaiter (R3): `more` is only a hint; a
// STRICTLY stronger waiter ships at once regardless of the batch gap.
func TestBatchMoreNeverOutranksAStrongerWaiter(t *testing.T) {
	t.Parallel()
	a, clk, liv, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)

	// A batch P3 holder says more: true; its release arms the gap.
	p3 := req("slot-strong", 3, 1000)
	p3.Batch = BatchHint{ID: "batch-slot-strong", More: true}
	if res := a.Acquire(p3); res.State != "granted" {
		t.Fatalf("the P3 holder = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	clk.advance(5 * time.Second)
	liv.markGone(1000)
	if res := a.Release(p3); res.State != "released" {
		t.Fatalf("release the P3 holder = %+v", res)
	}
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })

	// Inside the gap the WEAKER (P5) waiter still waits (the model stays warm
	// for the batch's next call) ...
	if res := a.Acquire(reqOn(fixtureCard, "gpu-weak", 5, 1002)); res.Grant != nil || res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "batch") {
		t.Fatalf("the P5 flip inside a batch's more-gap = %q refusal=%+v, want it held for the gap", res.State, res.Refusal)
	}
	// ... and a stronger (P1) waiter ships at once, inside the same gap (more
	// never outranks it; the P1's standing claim then keeps the P5 behind it).
	if res := a.Acquire(reqOn(fixtureCard, "gpu-strong", 1, 1001)); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the stronger P1 flip inside a batch's more-gap = %q refusal=%+v, want it shipped at once (more never outranks it)", res.State, res.Refusal)
	}
	// The P5 still waits — now behind the stronger P1's standing claim.
	if res := a.Acquire(reqOn(fixtureCard, "gpu-weak", 5, 1002)); res.Grant != nil {
		t.Fatalf("the P5 after the stronger P1 flipped inside a batch's more-gap = %q, want it waiting", res.State)
	}
}

// TestBatchReleaseReplay is the 2026-11-26 11:08-11:28 journal, condensed (plan
// section 1): a batch P3 holder on the card, a P2 pack check and a P1 take
// queued. Before the change the P4/P2 checks were refused `flip cool-off` for
// the holder's window and the card sat idle 20 minutes. With the change, when
// the P3 holder's job ends the P4 check ships at once (batch earns no
// cool-off); the P1 take ships behind it (a stronger waiter outranks the
// recorded P4 claim), and the P2 check queues behind the standing P1
// (higher_priority_waiter) — the card does not sit idle with work queued.
func TestBatchReleaseReplay(t *testing.T) {
	t.Parallel()
	a, clk, liv, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)

	// 11:19: the P3 holder (a batch render job) runs on the resident.
	p3 := req("holder-p3", 3, 1000)
	if res := a.Acquire(p3); res.State != "granted" {
		t.Fatalf("the P3 holder = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	clk.advance(5 * time.Second)
	// The holder's job ends: it releases. The batch P3 earns no warm hold.
	liv.markGone(1000)
	if res := a.Release(p3); res.State != "released" {
		t.Fatalf("release the P3 holder = %+v", res)
	}
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "peer.model" })

	// 11:13 of the journal: the P4 check ships at once — no flip cool-off
	// stood for the batch P3.
	if res := a.Acquire(reqOn(fixtureCard, "check-p4", 4, 1002)); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P4 check when the batch P3 ends = %q refusal=%+v, want it shipped at once (batch earns no cool-off)", res.State, res.Refusal)
	}
	// The P1 take (the video take) ships at once too: it is stronger than the
	// P4 check's standing claim.
	if res := a.Acquire(reqOn(fixtureCard, "take-p1", 1, 1001)); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P1 take when the batch P3 ends = %q refusal=%+v, want it shipped at once", res.State, res.Refusal)
	}
	// The P2 check queues behind the standing P1 take (the band order), not
	// idle.
	if res := a.Acquire(reqOn(fixtureCard, "check-p2", 2, 1002)); res.State == "granted" {
		t.Fatalf("the P2 check behind the standing P1 take = granted, want it to wait (higher_priority_waiter)")
	}
}

// parkedAfter grants slot-a the card for one job at priority, renews once
// naming it (the job runs) and once naming none (the boundary: the park).
func parkedAfter(t *testing.T, a *Arbiter, clk *fakeClock, priority int) Request {
	t.Helper()
	holder := req("slot-a", priority, 1000)
	if res := a.Acquire(holder); res.State != "granted" {
		t.Fatalf("holder: %q", res.State)
	}
	clk.advance(5 * time.Second)
	if res := a.Renew(holder); res.State != "renewed" {
		t.Fatalf("the job's heartbeat: %+v", res)
	}
	clk.advance(5 * time.Second)
	park := holder
	park.JobID = ""
	if res := a.Renew(park); res.State != "renewed" || res.Yielded {
		t.Fatalf("the park's first renewal: %+v", res)
	}
	return park
}

// A parked holder whose last job was batch yields to an equal claim at once
// (BATCH_RELEASE_PLAN item 3, R2): the idle-flip window assumes the model's
// next request is coming, and a batch's end is known. Until 2026-12-02 the
// batch-leaver mark was set at a release only, so the claim waited the whole
// window behind a finished batch job.
func TestAParkedBatchHolderYieldsToAnEqualClaimAtOnce(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false }) // every job is batch
	a.armResident(fixtureCard)
	park := parkedAfter(t, a, clk, 3)

	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 3, 1001))
	if res.State != "yielded" || res.Rule != "release=batch_done" {
		t.Fatalf("an equal claim on a parked batch holder = %q rule=%q, want yielded at once under release=batch_done", res.State, res.Rule)
	}
	clk.advance(5 * time.Second)
	if r := a.Renew(park); !r.Yielded {
		t.Fatalf("the park's next renewal carries no yield: %+v", r)
	}
}

// The window stands where it is meant to: for a coder turn's park, and for a
// batch park whose model still has work queued.
func TestTheIdleFlipWindowStandsForACoderParkAndForQueuedWork(t *testing.T) {
	t.Parallel()
	t.Run("a coder turn's park", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		a.SetCoderTurnReporter(func(string) bool { return true })
		a.armResident(fixtureCard)
		parkedAfter(t, a, clk, 3)
		if res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 3, 1001)); res.State == "yielded" || res.State == "granted" {
			t.Fatalf("an equal claim took a coder turn's park at once: %q", res.State)
		}
	})
	t.Run("the model's next job is queued", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		a.SetCoderTurnReporter(func(string) bool { return false })
		a.armResident(fixtureCard)
		holder := req("slot-a", 3, 1000)
		if res := a.Acquire(holder); res.State != "granted" {
			t.Fatalf("holder: %q", res.State)
		}
		// The queue's demand for the same model stands as a claim on the card.
		if err := a.store.insertClaim(fixtureCard, waitClaim{ClaimID: "c:queue-demand:job-next", OwnerID: "queue-demand", ClientID: "queue-demand", JobID: "job-next", Unit: holder.Unit, Priority: 3, CreatedAt: clk.now(), WaitStart: clk.now()}); err != nil {
			t.Fatalf("fixture claim: %v", err)
		}
		clk.advance(5 * time.Second)
		park := holder
		park.JobID = ""
		if res := a.Renew(park); res.State != "renewed" {
			t.Fatalf("park: %+v", res)
		}
		if res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 3, 1001)); res.State == "yielded" || res.State == "granted" {
			t.Fatalf("an equal claim took the card from a batch park whose model has work queued: %q", res.State)
		}
	})
}
