package arbiter

// flipjob_test.go: a flip in flight belongs to its job, not its owner (CO-18b,
// Persona-m's window 2026-11-13 13:15-13:40). The card-2's slot asks for each of its
// queued jobs under one lease: her P2 an excluded runtime job's ask shipped the resident's
// stop, and the slot's next P4 resident job, same lease, was granted on that
// flip with the stop of its own runtime — 49 stops, 12 resident restarts, and
// an excluded runtime started twice for one review.

import (
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// slotJob is one queued job of the fixture card's slot: every job of the slot
// asks under the slot's one lease owner.
func slotJob(job, unit string, prio int) Request {
	r := reqUnit(fixtureCard, "slot", unit, prio, 1000)
	r.JobID = job
	return r
}

func TestFlipInFlightIsItsJobsNotItsOwners(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 30000

	excluded_runtime := slotJob("review", excludedPeerKey, 2)
	resident := slotJob("q4-next", "model-coding", 4)

	stops, switches := 0, 0
	count := func(res Result) {
		if res.Grant == nil {
			return
		}
		switch res.Grant.Decision {
		case wire.RuntimeDecisionStop:
			stops++
		case wire.RuntimeDecisionSwitch:
			switches++
		}
	}

	first := a.Acquire(excluded_runtime)
	count(first)
	if first.State != "busy" || stops != 1 {
		t.Fatalf("the an excluded runtime job's ask = %q grant=%+v, want the flip's one stop", first.State, first.Grant)
	}
	a.disarmResident(fixtureCard) // the stop landed

	// The slot asks for its next job in turn, again and again, as it did
	// every few seconds in the window: none of these rides the flip.
	for i := 0; i < 3; i++ {
		res := a.Acquire(resident)
		count(res)
		if res.State != refusalKindHigherPriorityWaiter {
			t.Fatalf("ask %d: the slot's P4 job behind its P2 job's flip = %q, want %q", i, res.State, refusalKindHigherPriorityWaiter)
		}
		if res.Grant != nil {
			t.Fatalf("ask %d: the slot's P4 job got a decision for its own runtime: %+v", i, res.Grant)
		}
	}

	second := a.Acquire(excluded_runtime)
	count(second)
	if second.State != "granted" || second.Grant == nil || second.Grant.Decision != wire.RuntimeDecisionSwitch ||
		second.Grant.Runtime != excludedPeerKey || len(second.Grant.StoppedUnits) != 1 {
		t.Fatalf("the an excluded runtime job's retry = %q grant=%+v, want the flip's switch to the peer", second.State, second.Grant)
	}
	if stops != 1 || switches != 1 {
		t.Fatalf("one review: %d stops and %d switches, want one of each", stops, switches)
	}
}

func TestStrongerJobOfTheFlipOwnerTakesAPlainStart(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 30000

	if res := a.Acquire(slotJob("review", excludedPeerKey, 2)); res.State != "busy" {
		t.Fatalf("the an excluded runtime job's ask = %q, want the flip's busy", res.State)
	}
	a.disarmResident(fixtureCard)

	// Only a strictly stronger waiter displaces: the slot's P1 job passes the
	// flip job's P2 claim, and its grant is its own start, never the flip's
	// family (whose stopped_units would make it a stop of the resident).
	res := a.Acquire(slotJob("coder", "model-coding", 1))
	if res.State != "granted" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart ||
		len(res.StoppedUnits) != 0 {
		t.Fatalf("the slot's P1 job = %q grant=%+v stopped=%v, want a plain start", res.State, res.Grant, res.StoppedUnits)
	}
}

// TestEqualJobOfTheFlipOwnerTakesTheEmptiedCard replays the card-1 on
// 2026-11-25 12:30:59-12:36:20 (and seven more idle spells that day): the
// slot's P5 job on a swappable peer ended and its lease was released; the
// slot's P2 job asked for the resident and its ask shipped the peer's stop
// (the flip, busy). The queue then offered the slot's OTHER P2 job of the
// same runtime, and kept offering it every 30 s, never the flip's job again:
// each ask was refused higher_priority_waiter (the slot's busy ack named
// lease_held, no lease existing), and the emptied card sat idle until the
// flip job's claim lapsed five minutes later. An equal claim of the owner's
// own is the queue's own order (the ties, rules 3-4): the next job the queue
// offers takes the card on that one offer, with its own start.
func TestEqualJobOfTheFlipOwnerTakesTheEmptiedCard(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	loaded := ""
	a.SetResidencyReporter(func(string) bool { return loaded != "" })
	a.SetLoadedRuntimeReporter(func(string) string { return loaded })
	vr.free[fixtureCard] = 31000

	// The slot's P5 job runs and ends; its lease is released.
	p5 := slotJob("p5-peer", "model-coding", 5)
	if res := a.Acquire(p5); res.State != "granted" {
		t.Fatalf("the slot's P5 job = %q, want granted", res.State)
	}
	if res := a.Release(p5); res.State != "released" {
		t.Fatalf("the P5 job's release = %q, want released", res.State)
	}
	loaded, vr.free[fixtureCard] = "peer-x", 20000 // the peer stays loaded

	flipJob := slotJob("p2-first", "model-coding", 2)
	if res := a.Acquire(flipJob); res.State != "busy" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the slot's P2 job over the loaded peer = %q grant=%+v, want the flip's stop", res.State, res.Grant)
	}
	loaded, vr.free[fixtureCard] = "", 31000 // the stop landed, drain proven

	// The queue offers the slot's other P2 job of the same runtime: one offer.
	res := a.Acquire(slotJob("p2-next", "model-coding", 2))
	if res.State != "granted" {
		t.Fatalf("the slot's next P2 job on the emptied card = %q, want granted on its first offer", res.State)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart || len(res.StoppedUnits) != 0 {
		t.Fatalf("the next job's grant = %+v stopped=%v, want its own start (the flip family is its job's)", res.Grant, res.StoppedUnits)
	}
}

// TestEqualJobOfAnotherRuntimeTakesTheEmptiedCard is the same tie with the
// runtimes differing (the card-1 at 08:18:12 the same day: a P4 `card-a-q6` job's
// flip stopped `card-a-vision`, the slot's P4 inkling and excluded_runtime jobs were
// refused, and the card sat empty until 08:22:54). Only the weaker job of
// TestFlipInFlightIsItsJobsNotItsOwners stays barred.
func TestEqualJobOfAnotherRuntimeTakesTheEmptiedCard(t *testing.T) {
	t.Parallel()
	a, _, vr := newExcludedPeerArb(t)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 30000

	if res := a.Acquire(slotJob("review", excludedPeerKey, 2)); res.State != "busy" {
		t.Fatalf("the peer job's ask = %q, want the flip's busy", res.State)
	}
	a.disarmResident(fixtureCard) // the stop landed

	res := a.Acquire(slotJob("q-next", "model-coding", 2))
	if res.State != "granted" || res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStart ||
		len(res.StoppedUnits) != 0 {
		t.Fatalf("the slot's equal job of another runtime = %q grant=%+v stopped=%v, want its own start on its first offer",
			res.State, res.Grant, res.StoppedUnits)
	}
}
