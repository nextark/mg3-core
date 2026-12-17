package arbiter

// THE RANK MODEL (operator 2026-12-14): one internal rank decides every hand-off.
//
//	rank = priority*10 + (external ? 5 : 0)   // P0=0, LLM P1=10, personaA P1=15, P2 LLM=20, personaA P2=25 ...
//
// Lower = more urgent. An EXTERNAL (personaA) request ranks HALF a band below the
// managed one of the same band. The keep-warm carry (releasedExternalUntil) arms on
// EVERY non-yielded, non-batch-leaver release — managed AND personaA alike — and
// releaseGraceHolds holds exactly the requesters whose rank is STRICTLY WEAKER
// (larger) than the released holder's. The operator's "one exception" (an equal
// P1 personaA does NOT hold a P1 LLM) EMERGES from the rank: the LLM P1 (10) is
// stronger than the personaA P1 (15) it follows, so it takes the card at once with
// no special case. The old personaA/LLM special cases (coder-at-once hand,
// equal-external-waits table, P1-only carry, personaA-fairness exception) are
// REMOVED — this one comparison is the whole rule.
//
// Each test header states what fails on revert (falsifiable).

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// externalReleaseJob holds the card as an EXTERNAL (unit-less) personaA job at band
// prio and releases it — the operator's flux/model-render/krea2 batch shape. The carry must
// arm (the old code's h.role != "" gate never armed it: THE BUG).
func externalReleaseJob(t *testing.T, a *Arbiter, owner, job string, prio int) {
	t.Helper()
	a.SetCoderTurnReporter(func(string) bool { return false })
	r := borrower(owner, prio, 1001)
	r.JobID = job
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("the persona-a %s job's acquire = %q, want granted", job, res.State)
	}
	if res := a.Release(r); res.State != "released" {
		t.Fatalf("the persona-a %s job's release = %q, want released", job, res.State)
	}
}

// TestExternalReleaseCarriesTheHandoffWait is the operator's acceptance case (the
// 2026-12-14 incident): a personaA P2 flux/model-render/krea2 job finishes and releases; a
// LOWER (P3) model-s on a DIFFERENT runtime may NOT take the card inside the wait —
// the batch stays warm unless a higher priority shows up. REVERT-PROOF: with the
// carry's managed-only gate (h.role != "") restored, a personaA release arms NOTHING
// and the P3 model-s takes the card at once.
func TestExternalReleaseCarriesTheHandoffWait(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	externalReleaseJob(t, a, externalRender1, "model-render", 2)

	if a.releasedExternalUntil[fixtureCard].IsZero() {
		t.Fatal("the persona-a release did not arm the carry — the operator's bug is back")
	}
	clk.advance(time.Second)
	// A LOWER (P3) model-s on a different runtime (a genuine flip): it WAITS.
	lower := reqPeer("slot-lower", 3, 1002)
	lower.JobID = "model-s-1"
	if !a.releaseGraceHolds(lower, clk.now()) {
		t.Fatal("the P3 model-s took the card right after the persona-a job — the batch did not stay warm")
	}
	// The acquire path answers it with the carry's own rule.
	res := a.Acquire(lower)
	if res.State != "busy" || res.Grant != nil || res.Rule != "release=external_boundary_grace" {
		t.Fatalf("the P3 model-s inside the carry = %q grant=%+v rule=%q, want the carry wait",
			res.State, res.Grant, res.Rule)
	}
}

// TestHigherPriorityShowsUpTakesTheCardAtOnce is the operator's "unless a higher
// prio shows up" clause: after a personaA P2 job ends, a STRICTLY STRONGER (P1)
// requester is NOT held by the carry — P1 never waits for P2. The carry's own
// verdict (releaseGraceHolds) is the contract; the acquire path's flip machinery
// (which needs a live backing) is separate and unchanged. REVERT-PROOF: with the
// strictly-stronger exception removed the P1 would wait out the window.
func TestHigherPriorityShowsUpTakesTheCardAtOnce(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	externalReleaseJob(t, a, externalRender1, "model-render", 2)

	clk.advance(time.Second)
	strong := reqPeer("slot-strong", 1, 1003)
	strong.JobID = "model-s-urgent"
	if a.releaseGraceHolds(strong, clk.now()) {
		t.Fatal("the carry holds a P1 requester after a persona-a P2 job — P1 must never wait for P2")
	}
}

// TestEqualP1ExternalDoesNotHoldAP1LLM is the operator's ONE exception, emergent
// from the rank: a personaA P1 job ends; an equal-band P1 LLM (rank 10) is STRONGER
// than the personaA P1 (rank 15) it follows, so it takes the card at once — the LLM
// does NOT wait 120s after personaA. REVERT-PROOF: with a carved "equal external
// waits" rule (the old table) the P1 LLM would wait out the window.
func TestEqualP1ExternalDoesNotHoldAP1LLM(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	externalReleaseJob(t, a, externalRender1, "flux-1", 1)

	clk.advance(time.Second)
	// An equal-band (P1) LLM/coder claim on a DIFFERENT runtime: rank 10 < the
	// personaA's 15 -> at once. The unit must be host-RAM-excluded (peer.model,
	// the fixture's flip peer) so the loaded-runtime's-own-work exemption does
	// not mask the comparison — a managed unit reads as the lane's resident.
	llm := req("slot-llm", 1, 1002)
	llm.Unit = "peer.model"
	llm.JobID = "coder-1"
	if a.releaseGraceHolds(llm, clk.now()) {
		t.Fatal("the carry holds a P1 LLM after a persona-a P1 job — the operator's one exception is broken")
	}
}

// TestEqualBandExternalWaitsAfterAManagedRelease is the emergent half-band law:
// after a MANAGED P2 job ends, an EQUAL-band external personaA (rank 25) is WEAKER
// than the managed P2 holder (rank 20), so it WAITS the window — the live boundary
// grace's own law, now a consequence of the rank, not a carved table. REVERT-PROOF:
// with the equal-external exception restored (equal managed takes at once keyed on
// band, not rank) the equal external would take the card at once.
func TestEqualBandExternalWaitsAfterAManagedRelease(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	clk.advance(time.Second)
	ext := borrower(externalRender1, 2, 1001)
	ext.JobID = "render-1"
	if !a.releaseGraceHolds(ext, clk.now()) {
		t.Fatal("an equal-band external took the card at once after a managed release — the half-band law is broken")
	}
	if res := a.Acquire(ext); res.State != "busy" || res.Rule != "release=external_boundary_grace" {
		t.Fatalf("the equal external inside the carry = %q rule=%q, want the carry wait", res.State, res.Rule)
	}
}

// TestBatchStaysWarmAcrossItsOwnJobs is the operator's decisive requirement
// (2026-12-14): "I dont want if there are a batch of 10 render-model jobs in the queue each
// one to reload model-render". A personaA batch (flux.3/model-render/krea2) whose jobs run back-to-back
// must NOT reload between its own jobs: the batch's own next job is the SAME rank
// as the released holder, so releaseGraceHolds does NOT hold it (an equal rank is
// not weaker) and it takes the card at once. Only a STRICTLY WEAKER requester waits.
// REVERT-PROOF: with the carry holding equal-rank requesters too, the batch's own
// next job would wait the window and reload the render model.
func TestBatchStaysWarmAcrossItsOwnJobs(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return false })
	// the render model job 1 holds, finishes. The carry arms (rank 25 for a P2 personaA).
	j1 := borrower(externalRender1, 2, 1001)
	j1.JobID = "model-render"
	if res := a.Acquire(j1); res.State != "granted" {
		t.Fatalf("model-render acquire = %q, want granted", res.State)
	}
	if res := a.Release(j1); res.State != "released" {
		t.Fatalf("model-render release = %q, want released", res.State)
	}
	if a.releasedExternalUntil[fixtureCard].IsZero() {
		t.Fatal("the persona-a release did not arm the carry")
	}
	clk.advance(time.Second)
	// The batch's OWN next job (same owner, same rank): NOT held by the carry ->
	// no reload between the batch's own jobs. (The acquire path's flip machinery
	// is separate and unchanged; the carry's contract is releaseGraceHolds.)
	j2 := borrower(externalRender1, 2, 1001)
	j2.JobID = "model-render"
	if a.releaseGraceHolds(j2, clk.now()) {
		t.Fatal("the batch's own next job is held by its own carry — it would reload the render model between jobs")
	}
	// A LOWER model-s (rank 30) still waits the batch's warmth.
	lower := reqPeer("slot-lower", 3, 1002)
	lower.JobID = "model-s-1"
	if !a.releaseGraceHolds(lower, clk.now()) {
		t.Fatal("a lower model-s took the card inside the batch's warmth")
	}
}

// TestRankModel is the rank arithmetic itself: ×10 spacing, the personaA half-band,
// and the emergent ordering that makes the operator's one exception a comparison.
func TestRankModel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		req  Request
		want int
	}{
		{"P0 root", Request{Unit: "root", Priority: 0}, 0},
		{"LLM P1", Request{Unit: "model-coding", Priority: 1}, 10},
		{"persona-a P1", Request{Priority: 1}, 15},
		{"LLM P2", Request{Unit: "model-coding", Priority: 2}, 20},
		{"persona-a P2", Request{Priority: 2}, 25},
		{"LLM P3", Request{Unit: "model-coding", Priority: 3}, 30},
	}
	for _, c := range cases {
		if got := rankOf(c.req); got != c.want {
			t.Errorf("rankOf(%s) = %d, want %d", c.name, got, c.want)
		}
	}
	// The emergent ordering the whole model rests on.
	if !higherPriority(rankOf(Request{Unit: "x", Priority: 1}), rankOf(Request{Priority: 1})) {
		t.Error("LLM P1 (10) must be stronger than persona-a P1 (15)")
	}
	if !higherPriority(rankOf(Request{Priority: 1}), rankOf(Request{Unit: "x", Priority: 2})) {
		t.Error("persona-a P1 (15) must be stronger than LLM P2 (20)")
	}
	if higherPriority(rankOf(Request{Unit: "x", Priority: 1}), rankOf(Request{Unit: "x", Priority: 1})) {
		t.Error("equal ranks must not be stronger than each other")
	}
}

// warmHoldJob releases a MANAGED CODER job of the fixture card at band prio (the
// reporter knows it, so managedGrace is true and the release is a warm hold — the
// carry fires). The resident is loaded and holds the VRAM. The release is the
// job's end: the carry's clock starts here.
func warmHoldJob(t *testing.T, a *Arbiter, clk *fakeClock, owner, job string, prio int) {
	t.Helper()
	a.SetCoderTurnReporter(func(j string) bool { return j == job })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000 // the resident holds the VRAM
	r := req(owner, prio, 1000)
	r.JobID = job
	if res := a.Acquire(r); res.State != "granted" {
		t.Fatalf("the %s job's acquire = %q, want granted", job, res.State)
	}
	if res := a.Release(r); res.State != "released" {
		t.Fatalf("the %s job's release = %q, want released", job, res.State)
	}
	_ = clk
}

// TestLowerPriorityWaitsAfterARelease is the operator's acceptance case: a managed
// coder job finishes and its lease is released; a LOWER-priority (P3) requester
// may not take the card inside the wait — busy, no stop, its claim stands
// (INV-arbiter-11). The strictly-lower flip cool-off (D22) is the window that
// holds it. REVERT-PROOF: with the cool-off removed the P3 flipper would take the
// card at once.
func TestLowerPriorityWaitsAfterARelease(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	// A P2 coder job on the resident finishes: a warm hold.
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	// One second later a LOWER-priority (P3) requester asks: inside the wait it
	// waits — busy, no grant, no stop, its claim stands.
	clk.advance(time.Second)
	weaker := req("slot-weaker", 3, 1001)
	weaker.JobID = "turn-weaker"
	res := a.Acquire(weaker)
	if res.State != "busy" || res.Grant != nil {
		t.Fatalf("the P3 requester inside the wait = %q grant=%+v, want busy with no decision record",
			res.State, res.Grant)
	}
	if res.Refusal == nil {
		t.Fatalf("the P3 requester's refusal = nil, want a named wait")
	}
}

// TestEqualExternalWaitsTheCarryAfterARelease is the regression's subject (D24
// ruling 2): an EQUAL external (personaA) claim waits the card's personaA boundary
// grace after a managed coder job ends — the carry, generalized from P1-only.
// REVERT-PROOF: with the carry read at req.Priority == 1 only (the old code) an
// equal P2 external takes the card at once after a non-P1 release.
func TestEqualExternalWaitsTheCarryAfterARelease(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	// An EQUAL (P2) external claim waits the carry: busy, no stop, inside it.
	ext := borrower(externalRender1, 2, 1001)
	ext.JobID = "render-1"
	res := a.Acquire(ext)
	if res.State != "busy" || res.Grant != nil || res.Rule != "release=external_boundary_grace" {
		t.Fatalf("the equal external inside the carry = %q grant=%+v rule=%q, want the carry wait",
			res.State, res.Grant, res.Rule)
	}
	// Past the window the flip ships: the resident's stop.
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
	if res := a.Acquire(ext); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the equal external past the carry = %q grant=%+v, want the resident's stop",
			res.State, res.Grant)
	}
}

// TestEqualCoderTakesTheCardAtOnceAfterARelease is the zero-wait exception: an
// EQUAL coder/chat claim takes the card at once after the holder's job ends —
// never held (the coder-at-once ruling, D24 ruling 1). REVERT-PROOF: with the
// carry read by priority alone (no managed exception) the equal coder claim would
// wait out the window.
func TestEqualCoderTakesTheCardAtOnceAfterARelease(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	coder := req("slot-coder", 2, 1001)
	coder.JobID = "turn-coder"
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("the equal coder/chat claim at once = %q grant=%+v, want granted (no wait)",
			res.State, res.Grant)
	}
}

// TestEqualManagedNonCoderTakesTheCardAtOnceAfterARelease is the model-switch
// economy's guard at the release: an EQUAL managed NON-coder claim takes the card
// at once, exactly as an equal coder does. REVERT-PROOF: with the exception keyed
// on "equal AND coder" (not "equal AND managed") it would wait out the window.
// The peer arbiter's peer.model is a GENUINE non-adopt peer (it lane-maps to
// itself, not the resident), so this exercises the exception the regdir fixture's
// peer.model (which lane-maps to the resident) cannot.
func TestEqualManagedNonCoderTakesTheCardAtOnceAfterARelease(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	// An EQUAL (P2) managed non-adopt claim: a batch job on the peer unit. The
	// carry must NOT hold it (the equal-managed zero-wait exception).
	batch := reqPeer("slot-batch", 2, 1001)
	batch.JobID = "turn-batch"
	if a.releaseGraceHolds(batch, clk.now()) {
		t.Fatal("the carry holds an equal managed non-coder claim — the model-switch economy is broken")
	}
}

// TestStrictlyStrongerTakesTheCardAtOnceAfterARelease is the model-switch economy's
// guard: a STRICTLY stronger requester is never held — it takes the card at once,
// exactly as before. The peer arbiter's peer.model is a GENUINE non-adopt peer
// (it lane-maps to itself), so this exercises the stronger exception the regdir
// fixture's resident-naming requesters (masked by the adopt exemption) cannot.
// REVERT-PROOF: with the wait read as "any waiter waits" (no stronger exception)
// the P1 peer claim would wait.
func TestStrictlyStrongerTakesTheCardAtOnceAfterARelease(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	// A STRICTLY stronger (P1) managed peer claim: the carry must not hold it.
	strong := reqPeer("slot-strong", 1, 1001)
	if a.releaseGraceHolds(strong, clk.now()) {
		t.Fatal("the carry holds a strictly stronger claim — the model-switch economy is broken")
	}
}

// TestResidentOwnWorkIsNeverHeldByTheCarry is the anti-wedge guard (D22's rule: the
// wait bars the FLIP, not the runtime's own work): the carry never holds the loaded
// runtime's OWN work. The fixture gives the card a LONG personaA grace (300 s) and a
// SHORT cool-off (5 s), so the carry stands while the cool-off has lapsed — the
// adopt/loaded-work exemption is then the ONLY thing keeping the resident's own
// work off the wait, and removing it wedges the runtime. REVERT-PROOF: with the
// adopt/loaded-work exemption removed the carry holds the resident's own P3 work
// (releaseGraceHolds true) — the wedge.
func TestResidentOwnWorkIsNeverHeldByTheCarry(t *testing.T) {
	t.Parallel()
	// A long grace (300 s) and a short cool-off (5 s): the carry outlives the
	// cool-off, so the adopt exemption is the only guard in the window.
	a, clk := newPeerArb(t, `, "external_boundary_grace_secs": 300, "flip_cooloff_secs": 5`, newClock().now())
	a.SetCoderTurnReporter(func(j string) bool { return j == "turn-coder" })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000
	coder := req("slot", 2, 1000)
	coder.JobID = "turn-coder"
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("the coder job's acquire = %q, want granted", res.State)
	}
	if res := a.Release(coder); res.State != "released" {
		t.Fatalf("the coder job's release = %q, want released", res.State)
	}
	// Past the 5 s cool-off, well inside the 300 s carry: the carry stands, the
	// cool-off has lapsed.
	clk.advance(10 * time.Second)
	if a.releasedExternalUntil[fixtureCard].IsZero() || !a.releasedExternalUntil[fixtureCard].After(clk.now()) {
		t.Fatal("the carry did not stand inside the window")
	}
	if !a.coolOffUntil(fixtureCard, 3, false, clk.now()).IsZero() {
		t.Fatal("the cool-off did not lapse inside the window — the fixture does not isolate the exemption")
	}
	// The loaded runtime's OWN work is exempt from the carry: a P3 demand on the
	// resident runs ON it — nothing flips, nothing wedges.
	own := req("slot-own", 3, 1001)
	own.JobID = "turn-own"
	if a.releaseGraceHolds(own, clk.now()) {
		t.Fatal("the carry holds the loaded runtime's own P3 work — a wedge")
	}
}

// TestBatchEndGoesToTheBestWaiterAtOnce is the batch-leaver rule (2026-11-26) guard:
// a BATCH holder whose end is known does NOT carry the keep-warm wait — the card
// goes to the best waiter at once. REVERT-PROOF: with the carry firing on a batch
// release the next waiter would wait the window instead of taking the card at once.
func TestBatchEndGoesToTheBestWaiterAtOnce(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	// A P2 BATCH job (the reporter knows no coder turn) finishes: no warm hold.
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000
	job := req("slot", 2, 1000)
	job.JobID = "turn-batch"
	if res := a.Acquire(job); res.State != "granted" {
		t.Fatalf("the batch job's acquire = %q, want granted", res.State)
	}
	if res := a.Release(job); res.State != "released" {
		t.Fatalf("the batch job's release = %q, want released", res.State)
	}
	// The carry must NOT have fired for a batch end.
	if !a.releasedExternalUntil[fixtureCard].IsZero() {
		t.Fatalf("a batch end armed the keep-warm carry: until=%v", a.releasedExternalUntil[fixtureCard])
	}
	// The next waiter takes the card at once (no wait).
	clk.advance(time.Second)
	next := req("slot-next", 2, 1001)
	next.JobID = "turn-next"
	if res := a.Acquire(next); res.State != "granted" {
		t.Fatalf("the next waiter after a batch end = %q grant=%+v, want granted at once",
			res.State, res.Grant)
	}
}

// TestStandingCooloffKeepsItsAnswer is the defer rule (D22: "it defers to a
// standing cool-off (its why= line stays the answer)"): when the finished job was
// a coder turn (interactive evidence), the strictly weaker requester is held by the
// flip cool-off — the carry never preempts the cool-off's own refusal. The peer
// arbiter's peer.model is a GENUINE non-adopt peer, so the cooler-off defer (not
// the adopt exemption) is what answers. REVERT-PROOF: with the cool-off defer
// removed the carry would hold the weaker peer instead of deferring.
func TestStandingCooloffKeepsItsAnswer(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	warmHoldJob(t, a, clk, "slot", "turn-coder", 2)

	// A strictly weaker (P3) managed peer with a standing cool-off: the carry
	// must DEFER to the cool-off (return false), leaving its why= line the answer.
	weaker := reqPeer("slot-weaker", 3, 1001)
	if a.releaseGraceHolds(weaker, clk.now()) {
		t.Fatal("the carry preempts a standing cool-off — the cool-off's why= line is no longer the answer")
	}
	// And the acquire path's answer is the cool-off's, not the carry's.
	res := a.Acquire(weaker)
	if res.State != "busy" || res.Grant != nil || res.Rule != "release=cooloff" {
		t.Fatalf("the weaker peer with a standing cool-off = %q grant=%+v rule=%q, want the cool-off's answer",
			res.State, res.Grant, res.Rule)
	}
	if res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the weaker peer's refusal = %+v, want the cool-off's message", res.Refusal)
	}
}
