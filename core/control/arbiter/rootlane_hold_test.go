package arbiter

// The P0 ROOT LANE's post-turn keep-warm hold (operator 2026-12-14,
// docs/design/GRACE.md §3.1 "root lane hold", docs/an internal design note "The P0 root
// lane"): after the operator's P0 turn (rank 0) finishes, the card stays warm
// the card's root_lane_hold_secs (default 180 s) for his follow-up and NOBODY
// ELSE takes it. A P0 requester is never held by it (the operator's follow-up
// takes the card at once); the hold is cleared by the next grant (the
// follow-up IS the early end) or by the exported ReleaseRootLaneHold seam (the
// operator's explicit hand-off verb's wiring is a follow-up).
//
// Each test header states what fails on revert (falsifiable) and the mutation
// that proves it.

import (
	"testing"
	"time"
)

// rootLaneReleaseJob holds the card as a MANAGED job at the P0 root lane
// (priority 0, a named unit — the operator's own interactive turn shape) and
// releases it: not yielded, not a batch leaver. The root-lane hold must arm.
// The coder-turn reporter names the job interactive: the operator's P0 turn IS
// his interactive lane, and a leaver classification would strip the warm hold
// the root lane exists for (batchLeaverFree reads managedGrace).
func rootLaneReleaseJob(t *testing.T, a *Arbiter, owner, job string) {
	t.Helper()
	a.SetCoderTurnReporter(func(id string) bool { return id == job })
	r := reqResident(owner, 0, 1001) // the resident's own unit: a managed P0 turn
	r.JobID = job
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("the P0 root-lane job's acquire = %q, want granted", res.State)
	}
	if res := a.Release(r); res.State != "released" {
		t.Fatalf("the P0 root-lane job's release = %q, want released", res.State)
	}
}

// TestRootLaneReleaseArmsTheHold is the operator's first acceptance case: a P0
// turn finishes and releases; the card's root-lane hold arms (the card stays
// warm for the operator's follow-up) and a WEAKER requester waits inside it.
// REVERT-PROOF: with the release.go h.priority == 0 arm removed, the P0 release
// arms nothing and the P1 requester takes the card at once. Mutation: remove the
// arm in release.go's carry block.
func TestRootLaneReleaseArmsTheHold(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	rootLaneReleaseJob(t, a, "root-1", "root-turn-1")

	until := a.rootLaneHoldUntil[fixtureCard]
	if until.IsZero() {
		t.Fatal("the P0 release did not arm the root-lane hold — the operator's follow-up window is gone")
	}
	if want := clk.now().Add(180 * time.Second); !until.Equal(want) {
		t.Fatalf("the root-lane hold armed until %v, want %v (the card's 180 s default)", until, want)
	}
	// The standard rank carry is SKIPPED for a P0 release: rank 0 is never
	// weaker than anyone, so the personaA carry after a P0 release is inert — the
	// root window REPLACES it.
	if !a.releasedExternalUntil[fixtureCard].IsZero() {
		t.Fatal("a P0 release armed the persona-a carry too — the root window must REPLACE it, not stack")
	}

	clk.advance(time.Second)
	// A WEAKER requester (a P1 managed peer on a different runtimeITS: the
	// card stays warm for the operator.
	weaker := reqPeer("slot-weaker", 1, 1002)
	weaker.JobID = "weaker-1"
	res := a.Acquire(weaker)
	if res.State != "busy" || res.Grant != nil || res.Rule != "release=root_lane_hold" {
		t.Fatalf("the P1 requester inside the root-lane hold = %q grant=%+v rule=%q, want the root-lane wait",
			res.State, res.Grant, res.Rule)
	}
	if res.RetryAfter <= 0 {
		t.Fatal("the root-lane wait named no retry hint — the caller would poll blind")
	}
}

// TestRootLaneHoldNeverHoldsP0 is the operator's follow-up clause: inside the
// window, the operator's OWN P0 requester (rank 0) is NEVER held — his follow-up
// takes the card at once. REVERT-PROOF: with the rankOf(req) != 0 guard removed
// in decision.go, the P0 follow-up would wait out the hold it exists for.
// Mutation: drop the rankOf(req) != 0 condition in the acquire check.
func TestRootLaneHoldNeverHoldsP0(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	rootLaneReleaseJob(t, a, "root-1", "root-turn-1")

	clk.advance(time.Second)
	// The operator's follow-up: a P0 requester on the resident's own runtime.
	// Same owner + job as the released P0 holder: a resume of his own row (the
	// idempotent re-acquire), so the grant path re-reads his own live identity
	// instead of fencing an unproven new owner.
	follow := reqResident("root-1", 0, 1001)
	follow.JobID = "root-turn-1"
	if res := a.Acquire(follow); res.State != "granted" {
		t.Fatalf("the operator's P0 follow-up inside the hold = %q, want granted (rank 0 is never held)", res.State)
	}
}

// TestRootLaneHoldLapsesAtWindow is the bounded window: past the card's
// root_lane_hold_secs the hold lapses and a weaker requester is no longer held
// by it (the standard rules take over). REVERT-PROOF: an unbounded hold would
// keep refusing the weaker requester forever. Mutation: make the hold never
// lapse (drop the left > 0 condition).
func TestRootLaneHoldLapsesAtWindow(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, `, "root_lane_hold_secs": 10`, newClock().now())
	rootLaneReleaseJob(t, a, "root-1", "root-turn-1")

	weaker := reqPeer("slot-weaker", 1, 1002)
	weaker.JobID = "weaker-1"
	// Inside the 10 s window: held by the root lane.
	if res := a.Acquire(weaker); res.Rule != "release=root_lane_hold" {
		t.Fatalf("inside the window the weaker requester = rule %q, want release=root_lane_hold", res.Rule)
	}
	// Past the window: the root-lane hold no longer answers.
	clk.advance(11 * time.Second)
	if res := a.Acquire(weaker); res.Rule == "release=root_lane_hold" {
		t.Fatal("the root-lane hold outlived its window — it must lapse at root_lane_hold_secs")
	}
}

// TestRootLaneHoldClearsAtGrant is the early-end discipline: the operator's
// follow-up taking the card IS the early end of the hold — the grant clears
// rootLaneHoldUntil so the window never outlives the grant it guarded.
// REVERT-PROOF: without the grant.go clear, a later weaker requester would be
// held by a stale window. Mutation: remove the delete in grant.go's clear site.
func TestRootLaneHoldClearsAtGrant(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	rootLaneReleaseJob(t, a, "root-1", "root-turn-1")
	if a.rootLaneHoldUntil[fixtureCard].IsZero() {
		t.Fatal("precondition: the root-lane hold did not arm")
	}
	// The operator's follow-up grants (the early end). Same owner + job as the
	// released P0 holder: a resume of his own row (the idempotent re-acquire).
	follow := reqResident("root-1", 0, 1001)
	follow.JobID = "root-turn-1"
	if res := a.Acquire(follow); res.State != "granted" {
		t.Fatalf("the operator's P0 follow-up = %q, want granted", res.State)
	}
	if !a.rootLaneHoldUntil[fixtureCard].IsZero() {
		t.Fatalf("the root-lane hold survived the grant (until=%v) — the grant must clear it", a.rootLaneHoldUntil[fixtureCard])
	}
	_ = clk
}

// TestReleaseRootLaneHoldSeam is the exported early-release seam (the operator's
// explicit hand-off): it ends a standing hold and reports whether one stood; a
// second call is the idempotent no-op. REVERT-PROOF: a seam that never deletes
// would report true forever. Mutation: make ReleaseRootLaneHold a no-op.
func TestReleaseRootLaneHoldSeam(t *testing.T) {
	t.Parallel()
	a, _ := newPeerArb(t, "", newClock().now())
	rootLaneReleaseJob(t, a, "root-1", "root-turn-1")
	if !a.ReleaseRootLaneHold(fixtureCard) {
		t.Fatal("ReleaseRootLaneHold reported no standing hold, want true (the P0 release armed one)")
	}
	if a.ReleaseRootLaneHold(fixtureCard) {
		t.Fatal("a second ReleaseRootLaneHold reported a hold, want false (idempotent no-op)")
	}
	if !a.rootLaneHoldUntil[fixtureCard].IsZero() {
		t.Fatal("the hold survived ReleaseRootLaneHold")
	}
}

// TestCardRootLaneHoldDefault is the knob's one reader with its one default: an
// unconfigured card reads the compiled 180 s default; a configured
// root_lane_hold_secs wins. REVERT-PROOF: a reader that zeroes an absent knob
// would give the root lane no window. Mutation: return 0 for an absent knob.
func TestCardRootLaneHoldDefault(t *testing.T) {
	t.Parallel()
	a, _ := newPeerArb(t, "", newClock().now())
	if got := a.cardRootLaneHold(fixtureCard); got != 180*time.Second {
		t.Fatalf("cardRootLaneHold(default) = %v, want 180s (the compiled default)", got)
	}
	b, _ := newPeerArb(t, `, "root_lane_hold_secs": 42`, newClock().now())
	if got := b.cardRootLaneHold(fixtureCard); got != 42*time.Second {
		t.Fatalf("cardRootLaneHold(configured 42) = %v, want 42s", got)
	}
}
