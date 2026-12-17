package arbiter

import (
	"testing"
	"time"
)

// TestIdleParkYieldReachesTheHolder pins PLAN.md F3 (incident 2026-11-04, O3):
// a parked managed holder (no job) facing an equal-priority external waiter is
// told to yield on its very next renewal, the waiter's retry hint is the
// idle-flip interval rather than the 300 s refusal window, and once the holder
// releases the waiter is granted on its next acquire.
func TestIdleParkYieldReachesTheHolder(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	coder := req("coder", 2, 1000) // a managed runtime, P2
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("coder acquire = %q, want granted", res.State)
	}
	park := coder
	park.JobID = "" // the warm-join park: renewals name no job
	if res := a.Renew(park); res.State != "renewed" || res.Yielded {
		t.Fatalf("parked renew before any waiter = %q yielded=%v, want a plain renewal", res.State, res.Yielded)
	}

	render := req("gpu-persona-a-render", 2, 1001)
	render.Unit = ""           // external, equal priority
	first := a.Acquire(render) // the first idle observation anchors the clock
	if first.State == "granted" {
		t.Fatalf("the external waiter took a parked managed card on its first ask: %q", first.State)
	}
	clk.advance(31 * time.Second) // past managed_idle_flip_secs
	second := a.Acquire(render)
	if second.State != "yielded" || !second.Yielded || second.YieldReason != yieldReasonIdleFlip {
		t.Fatalf("second ask = %q yielded=%v reason=%q, want the idle-flip yield", second.State, second.Yielded, second.YieldReason)
	}
	if second.RetryAfter <= 0 || second.RetryAfter > a.cardManagedIdleFlip(fixtureCard) {
		t.Fatalf("the waiter's retry hint = %s, want within the idle-flip interval %s", second.RetryAfter, a.cardManagedIdleFlip(fixtureCard))
	}

	// The parked holder hears it on its next renewal, at equal priority.
	renew := a.Renew(park)
	if renew.State != "renewed" || !renew.Yielded || renew.YieldReason != yieldReasonIdleFlip || renew.YieldPriority != 2 {
		t.Fatalf("parked holder's renew = %q yielded=%v reason=%q prio=%d, want the delivered idle-flip yield",
			renew.State, renew.Yielded, renew.YieldReason, renew.YieldPriority)
	}

	// It ends its park (INV-execution-20) and the waiter takes the card within
	// one flip cycle: the first ask may stop the loaded resident ("busy" with
	// the stop grant), the next ask is the grant. Never another yield.
	if res := a.Release(park); res.State != "released" {
		t.Fatalf("coder release = %q, want released", res.State)
	}
	var last Result
	for i := 0; i < 3; i++ {
		clk.advance(2 * time.Second)
		last = a.Acquire(render)
		if last.State == "granted" {
			return
		}
		if last.State == "yielded" {
			t.Fatalf("after the park ended the waiter was told to yield again: %+v", last.Refusal)
		}
	}
	t.Fatalf("the waiter after the park ended never got the card: %q %+v", last.State, last.Refusal)
}

// TestIdleFlipYieldClearsWhenTheWaiterLeaves: the persisted mark stands only
// while a foreign claim waits; a withdrawn waiter lets the park continue.
func TestIdleFlipYieldClearsWhenTheWaiterLeaves(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	coder := req("coder", 2, 1000)
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("coder acquire = %q", res.State)
	}
	park := coder
	park.JobID = ""
	render := req("gpu-persona-a-render", 2, 1001)
	render.Unit = ""
	_ = a.Acquire(render)
	clk.advance(31 * time.Second)
	if res := a.Acquire(render); res.State != "yielded" {
		t.Fatalf("second ask = %q, want yielded", res.State)
	}
	if res := a.Release(render); res.State != "released" { // the waiter withdraws its claim
		t.Fatalf("waiter withdrawal = %q, want released", res.State)
	}
	if res := a.Renew(park); res.State != "renewed" || res.Yielded {
		t.Fatalf("renew after the waiter left = %q yielded=%v, want the park to go on", res.State, res.Yielded)
	}
	row, ok, _ := a.store.ownerState("coder")
	if !ok || row.yielded {
		t.Fatalf("the yield mark must clear once nobody waits (ok=%v yielded=%v)", ok, row.yielded)
	}
}

// TestActiveManagedWorkIsNotYieldedToAnEqualWaiter keeps the Yield Law: a
// managed holder IN a job never yields to an equal-priority external request.
func TestActiveManagedWorkIsNotYieldedToAnEqualWaiter(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	coder := req("coder", 2, 1000)
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("coder acquire = %q", res.State)
	}
	render := req("gpu-persona-a-render", 2, 1001)
	render.Unit = ""
	for i := 0; i < 4; i++ {
		clk.advance(31 * time.Second)
		if res := a.Renew(coder); res.State != "renewed" || res.Yielded { // working: renewals name the job
			t.Fatalf("working holder's renew = %q yielded=%v", res.State, res.Yielded)
		}
		if res := a.Acquire(render); res.State == "granted" || res.State == "yielded" {
			t.Fatalf("an equal-priority external request moved active managed work: %q", res.State)
		}
	}
}
