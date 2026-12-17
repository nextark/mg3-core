package arbiter

// THE IDLE-FLIP RULE (operator 2026-11-01): "when the managed holder is idle
// (not actively in a job), let a same-or-higher-priority external request
// flip it at the next cycle instead of parking 300s." The yield law's
// ACTIVE-work protection (the 2026-10-31 bug: an external P2 QC call taking
// the card from an active P1 managed subagent) is preserved exactly.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

func TestIdleFlipYieldsToAnEqualP1ExternalAfterTheBoundaryGrace(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	holder := req("coder", 1, 1000)
	if got := a.Acquire(holder); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	a.Renew(parkRenew(holder))

	// The first external observation anchors the G2 idle clock (the
	// the original's lease.pop("idle_since") semantics); the flip fires once the
	// idle threshold is REAL past the anchor — the requester's retry cycle
	// (~6s in the live lease cadence), never the 300s park.
	ext := req("render", 1, 2001)
	ext.Unit = "" // an external (unit-less) caller at the SAME priority
	if got := a.Acquire(ext); got.State == "granted" {
		t.Fatalf("the anchor cycle must not hand the card over mid-decision: %+v", got)
	}
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard))
	got := a.Acquire(ext)
	if got.State != "yielded" {
		t.Fatalf("an idle managed park must yield to a same-prio external at the cycle, got %q (%+v)", got.State, got)
	}
}

func TestActiveManagedTurnStillRefusesExternal(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	// The turn is ACTIVE: its heartbeats name the backed job (activity) no
	// matter how long the turn runs.
	for i := 0; i < 4; i++ {
		clk.advance(30 * time.Second)
		hb := req("coder", 1, 1000) // JobID "job-coder": backed work activity
		if got := a.Renew(hb); got.State != "renewed" {
			t.Fatalf("managed renewal = %q", got.State)
		}
	}
	ext := req("render", 1, 2001)
	ext.Unit = ""
	if got := a.Acquire(ext); got.State == "granted" || got.State == "yielded" {
		t.Fatalf("an external must never take an ACTIVE managed turn's card (2026-10-31 law), got %q", got.State)
	}
	// A unit load for the admitted job is part of the turn (F7, CO-10): the
	// slot renews naming the job every heartbeat while the swap runs, and an
	// equal-priority external polling all along never sees the idle clock run.
	for i := 0; i < 12; i++ {
		clk.advance(5 * time.Second)
		if got := a.Renew(req("coder", 1, 1000)); got.State != "renewed" || got.Yielded {
			t.Fatalf("load heartbeat %d: renewal = %q yield=%v, want renewed without a yield", i, got.State, got.Yielded)
		}
		if got := a.Acquire(ext); got.State == "granted" || got.State == "yielded" {
			t.Fatalf("load heartbeat %d: a same-priority external flipped a renewing turn mid-load, got %q", i, got.State)
		}
	}
}

func TestLowerPriorityExternalWaitsOutTheIdlePark(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)

	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	clk.advance(config.DefaultManagedIdleFlip + 5*time.Second)

	ext := req("render", 2, 2001) // P2: LOWER priority than the parked P1
	ext.Unit = ""
	if got := a.Acquire(ext); got.State == "granted" || got.State == "yielded" {
		t.Fatalf("a lower-priority external must wait out the park (the warm-join survives noise), got %q", got.State)
	}
}

// THE STARVATION BOUND (2026-11-02): a lower-priority external claim that has
// waited the scheduling law's one starvation bound flips an IDLE park whatever
// its priority (a P2 render starved unbounded behind an always-refreshed P1
// park live). Active managed work is still never taken.
func TestStarvedLowerPriorityExternalFlipsAnIdlePark(t *testing.T) {
	t.Parallel()
	a, clk := newArbWithBandWaits(t, uniformWaits(60))
	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	ext := req("render", 2, 2001) // P2: lower than the parked P1
	ext.Unit = ""
	clk.advance(config.DefaultManagedIdleFlip + 5*time.Second)
	if got := a.Acquire(ext); got.State == "granted" || got.State == "yielded" {
		t.Fatalf("a young lower-priority claim still waits out the park, got %q", got.State)
	}
	// Its claim is now recorded; the park is refreshed by work but idle at
	// every observation the requester makes. Past the bound the claim is strong.
	clk.advance(61 * time.Second)
	got := a.Acquire(ext)
	if got.State != "yielded" {
		t.Fatalf("a claim older than the starvation bound must flip an idle park, got %q (%+v)", got.State, got)
	}
}

func TestStarvedExternalNeverTakesActiveWork(t *testing.T) {
	t.Parallel()
	a, clk := newArbWithBandWaits(t, uniformWaits(60))
	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	ext := req("render", 2, 2001)
	ext.Unit = ""
	a.Acquire(ext) // the claim's arrival
	for i := 0; i < 4; i++ {
		clk.advance(30 * time.Second)
		if got := a.Renew(req("coder", 1, 1000)); got.State != "renewed" { // active: backed-job heartbeats
			t.Fatalf("managed renewal = %q", got.State)
		}
	}
	if got := a.Acquire(ext); got.State == "granted" || got.State == "yielded" {
		t.Fatalf("a starved claim must still never take ACTIVE managed work, got %q", got.State)
	}
}

// The refused requester's wait facts (WaitReportFor): rank among the card's
// claims, the parked holder it waits behind, and the instants the arbiter's
// own rules would act for it. A weaker claim gets no flip instant but a
// starvation instant; a same-priority claim gets the flip instant.
func TestWaitReportNamesRankHolderAndTheInstantsThatFree(t *testing.T) {
	t.Parallel()
	a, clk := newArbWithBandWaits(t, uniformWaits(600))
	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", got.State)
	}
	clk.advance(10 * time.Second)
	weak := req("render", 2, 2001)
	weak.Unit = ""
	a.Acquire(weak) // refused: its claim is recorded; the idle clock anchors
	clk.advance(5 * time.Second)
	rep := a.WaitReportFor(fixtureCard, "render", 2)
	if !rep.Found || rep.Position != 1 || rep.Ahead != 0 {
		t.Fatalf("wait report = %+v, want found at position 1 with nothing ahead", rep)
	}
	if rep.Holder == nil || rep.Holder.Role != "model-coding" || rep.Holder.Priority != 1 || rep.Holder.Phase != "parked" || rep.Holder.IdleSecs < 4 {
		t.Fatalf("holder = %+v, want the parked P1 coder with its idle age", rep.Holder)
	}
	if rep.FlipInSecs != nil {
		t.Fatalf("a weaker claim has no flip instant, got %v", *rep.FlipInSecs)
	}
	if rep.StarvationInSecs == nil || *rep.StarvationInSecs > 600 || *rep.StarvationInSecs < 590 {
		t.Fatalf("starvation instant = %v, want ~595 s (600 s bound minus ~5 s waited)", rep.StarvationInSecs)
	}
	same := req("render2", 1, 2002)
	same.Unit = ""
	a.Acquire(same)
	rep2 := a.WaitReportFor(fixtureCard, "render2", 1)
	if rep2.Position != 1 || rep2.Ahead != 0 {
		t.Fatalf("a P1 claim ranks ahead of the P2 claim: %+v", rep2)
	}
	if rep2.FlipInSecs == nil || *rep2.FlipInSecs > config.DefaultManagedIdleFlip.Seconds() {
		t.Fatalf("a same-priority claim has the flip instant, got %v", rep2.FlipInSecs)
	}
	weakAgain := a.WaitReportFor(fixtureCard, "render", 2)
	if weakAgain.Position != 2 || weakAgain.Ahead != 1 {
		t.Fatalf("the P2 claim now ranks second: %+v", weakAgain)
	}
	if none := a.WaitReportFor(fixtureCard, "nobody", 3); none.Found {
		t.Fatalf("a requester without a claim has no report: %+v", none)
	}
}

// A claim behind an EXTERNAL holder (another render) sees it as role
// "external", active, with no flip instant — it waits for the release.
func TestWaitReportShowsAnExternalHolder(t *testing.T) {
	t.Parallel()
	a, clk := newArbWithBandWaits(t, uniformWaits(600))
	first := req("render-a", 1, 1001) // a pid the liveness fixture proves live
	first.Unit = ""
	if got := a.Acquire(first); got.State != "granted" {
		t.Fatalf("external acquire = %q, want granted", got.State)
	}
	clk.advance(5 * time.Second)
	second := req("render-b", 1, 1002)
	second.Unit = ""
	a.Acquire(second) // refused behind the first render
	rep := a.WaitReportFor(fixtureCard, "render-b", 1)
	if !rep.Found || rep.Holder == nil || rep.Holder.Role != "external" || rep.Holder.Phase != "active" || rep.FlipInSecs != nil {
		t.Fatalf("wait report behind an external holder = %+v (holder %+v)", rep, rep.Holder)
	}
}
