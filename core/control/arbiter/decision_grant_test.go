package arbiter

// The arbiter's runtime decision records + the cooperative-yield retry hint +
// the unit-row exclusion class (the D15 runtime.grant source).
//
// The grant IS the arbiter's decision record (INV-arbiter-4/5 -> the
// execution plane's grant-gated start transactions, INV-execution-5/6):
//   - a fresh grant mints a start record (entry, the entry's resident runtime
//     from the registry — config truth, never a caller model name — the grant
//     identity + expiry, and the job);
//   - the flip grant (stop A, start B) mints ONE switch record (the same
//     grant family);
//   - a lease-ending release mints a stop record;
//   - recording demand NEVER mints one (9f91723: recording demand is never a
//     grant).
//
// The cooperative-yield outcome carries the configured refusal-freshness
// window as its retry hint (the refusal table's "refresh by the retry hint"),
// the honest zero when the card configures none.
//
// The host-RAM exclusion class derives from the queue-published UNIT
// (demandUnit's rule) or the lease's own recorded unit — never the wire body's
// role hint (off-spec per the closed-key decode, 0508ca1).

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// seedRow persists a holder row (the arbiter5a_test.go seeded-state pattern)
// on a card, with its cooperative-yield window when asked.
func seedRow(t *testing.T, a *Arbiter, clk *fakeClock, card, owner string, prio, pid int, startTicks int64, role string, yielded bool, yieldUntil time.Time) {
	t.Helper()
	h := &holder{
		id:                owner,
		role:              role,
		priority:          prio,
		card:              card,
		phase:             LeasePhaseActive,
		jobID:             "job-" + owner,
		start:             clk.now(),
		expiry:            clk.now().Add(900 * time.Second),
		lastHB:            clk.now(),
		claimedPID:        pid,
		claimedStartTicks: startTicks,
		livePID:           pid,
		liveStartTicks:    startTicks,
		yielded:           yielded,
		yieldUntil:        yieldUntil,
	}
	if err := a.store.insert(h, card); err != nil {
		t.Fatalf("seed row %s: %v", owner, err)
	}
}

// TestGrantMintsTheStartDecisionRecord: the granted lease's decision record is
// the start authority the execution plane consumes (POS), correctly identified
// (entry, the registry's resident runtime, grant identity + expiry, job) and
// well-formed against its own wire contract. NEG: a refused request carries no
// record and recording demand never does.
func TestGrantMintsTheStartDecisionRecord(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	res := a.Acquire(req("h", 2, 1000))
	if res.State != "granted" {
		t.Fatalf("Acquire = %q, want granted", res.State)
	}
	g := res.Grant
	if g == nil {
		t.Fatal("a granted lease must carry the arbiter's runtime decision record")
	}
	if g.Decision != wire.RuntimeDecisionStart {
		t.Errorf("decision = %q, want %q (a fresh grant is a start)", g.Decision, wire.RuntimeDecisionStart)
	}
	if g.Entry != fixtureCard {
		t.Errorf("entry = %q, want %q", g.Entry, fixtureCard)
	}
	if g.Runtime != "model-coding" {
		t.Errorf("runtime = %q, want the registry's resident_model_key (config truth, never a caller model name)", g.Runtime)
	}
	if g.GrantID != "h" || g.JobID != "job-h" {
		t.Errorf("grant identity = (%q, %q), want (h, job-h)", g.GrantID, g.JobID)
	}
	if want := float64(clk.now().Add(900 * time.Second).Unix()); g.ExpiresAt != want {
		t.Errorf("expires_at = %v, want the recorded lease expiry %v", g.ExpiresAt, want)
	}
	if len(g.StoppedUnits) != 0 {
		t.Errorf("a start stops nothing, got stopped_units %v", g.StoppedUnits)
	}
	if err := g.Validate(); err != nil {
		t.Fatalf("the minted record must be valid against its own wire contract: %v", err)
	}

	// NEG: a refusal mints no record (a decision that granted nothing).
	if res := a.Acquire(req("w", 3, 1001)); res.Grant != nil {
		t.Fatalf("a refused request must carry no decision record, got %+v", res.Grant)
	}
	// NEG: recording demand is NEVER a grant (9f91723 stays true).
	seedRow(t, a, clk, fixtureCard, "excl", 2, 1000, 999, "excluded-runtime-125b", false, time.Time{})
	dem := a.RecordDemand(Request{Card: thirdCard, Owner: "excl", Unit: "excluded-runtime-125b",
		JobID: "job-waiting", Priority: 2, TTLSeconds: 300, OwnerPID: 1000, Reason: "waiting demand"})
	if dem.State != DemandRecorded {
		t.Fatalf("RecordDemand = %q, want %q", dem.State, DemandRecorded)
	}
	if dem.Grant != nil {
		t.Fatalf("a recorded demand must never carry a grant record, got %+v", dem.Grant)
	}
}

// TestFlipGrantIsOneSwitchDecisionRecord: the flip grant (stop A, start B on
// the entry) is ONE grant family — one switch record naming the stopped unit,
// carrying the same grant identity + expiry a start would (the retryhint
// suite's direct-grant pattern: a real flip-over-yield is not reachable
// through the public Acquire surface, arbiter5a_test.go's note).
func TestFlipGrantIsOneSwitchDecisionRecord(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	bounds, ok := a.reg.CardArbiterBounds(fixtureCard)
	if !ok {
		t.Fatal("the fixture card must carry arbiter bounds")
	}
	winner := &holder{
		id: "h", role: "model-chat", priority: 2, card: fixtureCard,
		phase: LeasePhaseActive, start: clk.now(), expiry: clk.now().Add(900 * time.Second),
		claimedPID: 1000, claimedStartTicks: 999, livePID: 1000, liveStartTicks: 999,
		yielded: true, yieldUntil: clk.now().Add(60 * time.Second), // open yield window
	}
	ls := newLeaseState(fixtureCard, clk.now(), a.checkerFor(fixtureCard))
	ls.add(winner)
	res := a.grant(ls, req("w", 1, 1002), bounds, winner)
	if res.State != "granted" {
		t.Fatalf("flip grant = %q, want granted", res.State)
	}
	g := res.Grant
	if g == nil {
		t.Fatal("the flip grant must carry the arbiter's runtime decision record")
	}
	if g.Decision != wire.RuntimeDecisionSwitch {
		t.Fatalf("decision = %q, want %q (stop A, start B is one decision record)", g.Decision, wire.RuntimeDecisionSwitch)
	}
	if len(g.StoppedUnits) != 1 || g.StoppedUnits[0] != "model-chat" {
		t.Fatalf("stopped_units = %v, want [model-chat] (the surrendered unit)", g.StoppedUnits)
	}
	if g.GrantID != "w" || g.JobID != "job-w" || g.Runtime != "model-coding" || g.Entry != fixtureCard {
		t.Fatalf("flip record identity = %+v, want the granted lease on the entry's resident runtime", g)
	}
	if err := g.Validate(); err != nil {
		t.Fatalf("the minted switch record must be valid: %v", err)
	}
}

// TestReleaseMintsTheStopDecisionRecord: the lease-ending release is the
// arbiter's decision that the entry's runtime stops (the release-side restore
// of INV-arbiter-5 rides it). NEG: the waiting-claim cancel (a release that
// ends no lease) mints no record.
func TestReleaseMintsTheStopDecisionRecord(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("Acquire = %q, want granted", res.State)
	}
	res := a.Release(req("h", 2, 1000))
	if res.State != "released" {
		t.Fatalf("Release = %q, want released", res.State)
	}
	g := res.Grant
	if g == nil {
		t.Fatal("a lease-ending release must carry the stop decision record")
	}
	if g.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("decision = %q, want %q", g.Decision, wire.RuntimeDecisionStop)
	}
	if g.Runtime != "model-coding" || g.Entry != fixtureCard || g.GrantID != "h" {
		t.Fatalf("stop record = %+v, want the entry's resident runtime stopped for the ended lease", g)
	}
	if err := g.Validate(); err != nil {
		t.Fatalf("the minted stop record must be valid: %v", err)
	}
}

// TestYieldOutcomeCarriesTheAskAgainHint: the cooperative-yield outcome (the
// wire `busy` row — the refusal table's "the holder yields at its next job
// boundary") leaves a waiting claim, so its retry hint is the one every
// waiting answer carries: the card's managed idle-flip threshold, inside the
// claim's life (grant.go askAgainHint; until 2026-11-11 it was the freshness
// window itself, and a client that obeyed it arrived after its claim died).
// Both yield outcomes carry it (the ordinary cooperative yield and the
// excluded holder's host-RAM-priority yield), and so does a card that
// configures no freshness window. (Driven at the engine seam the retryhint
// suite uses: a row-reconstructed holder never carries a yield window —
// store.insert persists yielded=0 — so the yield outcomes are driven the way
// grant() is driven there.)
func TestYieldOutcomeCarriesTheAskAgainHint(t *testing.T) {
	a, clk, _, _, hs := newArb(t, false)
	bounds, ok := a.reg.CardArbiterBounds(fixtureCard)
	if !ok {
		t.Fatal("the fixture card must carry arbiter bounds")
	}
	winner := &holder{
		id: "h", role: "model-coding", priority: 2, card: fixtureCard,
		phase: LeasePhaseActive, start: clk.now(), expiry: clk.now().Add(900 * time.Second),
		claimedPID: 1000, claimedStartTicks: 999, livePID: 1000, liveStartTicks: 999,
		yielded: true, yieldUntil: clk.now().Add(60 * time.Second), // open yield window
	}
	ls := newLeaseState(fixtureCard, clk.now(), a.checkerFor(fixtureCard))
	ls.add(winner)
	res := a.cooperativeYield(ls, req("pushy", 1, 1002), winner, bounds)
	if res.State != "yielded" {
		t.Fatalf("cooperativeYield = %q, want yielded", res.State)
	}
	hint := int(a.cardManagedIdleFlip(fixtureCard) / time.Second)
	if fresh := int(a.claimFresh(fixtureCard) / time.Second); hint <= 0 || hint >= fresh {
		t.Fatalf("the fixture's idle-flip threshold (%d s) must fall inside its claim life (%d s)", hint, fresh)
	}
	assertHint(t, res, hint)

	// The excluded holder's host-RAM-priority yield (grant()'s excluded
	// branch) carries the same hint.
	hs.excluded("excluded-runtime-125b")
	excl := *winner
	excl.id = "excl"
	excl.role = "excluded-runtime-125b"
	excl.hostExcluded = true
	ls2 := newLeaseState(fixtureCard, clk.now(), a.checkerFor(fixtureCard))
	ls2.add(&excl)
	res = a.grant(ls2, req("pushy", 1, 1002), bounds, &excl)
	if res.State != "yielded" || res.YieldReason != refusalKindHostLock {
		t.Fatalf("excluded-holder yield = %q (%q), want yielded/%q", res.State, res.YieldReason, refusalKindHostLock)
	}
	assertHint(t, res, hint)

	// thirdCard carries no refusal_fresh_secs: its claims have no life to
	// outrun, and the hint is still when asking again is useful.
	bounds3, ok := a.reg.CardArbiterBounds(thirdCard)
	if !ok {
		t.Fatal("thirdCard must carry arbiter bounds")
	}
	res = a.cooperativeYield(newLeaseState(thirdCard, clk.now(), a.checkerFor(thirdCard)),
		reqOn(thirdCard, "pushy", 1, 1002), winner, bounds3)
	if res.State != "yielded" {
		t.Fatalf("cooperativeYield on thirdCard = %q, want yielded", res.State)
	}
	assertHint(t, res, int(a.cardManagedIdleFlip(thirdCard)/time.Second))
}

// TestUnitRowsDriveTheExclusionClass: the host-RAM class derives from the
// queue-published UNIT (demandUnit's rule — a registered model key) or the
// lease's own recorded unit. The Request type now carries no other classable
// carrier at all (the legacy role hint is deleted — it cannot be consulted).
// POS: the excluded unit arms the derived host lock (and the class's
// cross-card effect follows). NEG: an ordinary unit is unaffected — and a
// request naming NO unit is never exclusion-classed.
func TestUnitRowsDriveTheExclusionClass(t *testing.T) {
	// NEG (the class follows the request's UNIT and nothing else): the
	// request names the ordinary unit — the lease is unaffected by any
	// exclusion state.
	a, _, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	ordinary := reqUnit(fixtureCard, "plain", "model-coding-4", 2, 1000)
	if res := a.Acquire(ordinary); res.State != "granted" {
		t.Fatalf("ordinary-unit request = %q, want granted", res.State)
	}
	if rep := a.Claimable(fixtureCard); rep.HostRAM.Held {
		t.Fatalf("an ordinary unit must never classify a lease, got host lock %+v", rep.HostRAM)
	}

	// POS: the excluded unit arms the derived host lock (the lease's own
	// recorded unit is the row-side source) and its cross-card effect follows.
	a2, clk, _, vr2, hs2 := newArb(t, false)
	hs2.excluded("excluded-runtime-125b")
	vr2.free[thirdCard] = 50000
	if res := a2.Acquire(reqUnit(fixtureCard, "excl", "excluded-runtime-125b", 2, 1000)); res.State != "granted" {
		t.Fatalf("excluded-unit request = %q, want granted", res.State)
	}
	rep := a2.Claimable(fixtureCard)
	if !rep.HostRAM.Held || rep.HostRAM.HeldBy != "excl" {
		t.Fatalf("host lock = %+v, want held by excl (the excluded unit arms it)", rep.HostRAM)
	}
	if res := a2.Acquire(reqUnit(thirdCard, "plain2", "model-coding-4", 1, 1001)); res.State != refusalKindHostLock {
		t.Fatalf("ordinary admission under the held exclusion = %q, want %q (the class's cross-card effect)", res.State, refusalKindHostLock)
	}

	// NEG (the fresh decision's clean cut): a request naming no unit is not
	// exclusion-classed at decision time — its own recorded unit holds the
	// lock and the lock blocks it like any non-excluded request (the
	// own-holder admit requires NAMING the unit). Contrast: the same request
	// naming its unit admits.
	bounds, _ := a2.reg.CardArbiterBounds(fixtureCard)
	ls := newLeaseState(fixtureCard, clk.now(), a2.checkerFor(fixtureCard))
	unitless := Request{Card: fixtureCard, Owner: "excl", Priority: 2, TTLSeconds: 300, OwnerPID: 1000}
	if got, _ := a2.hostLockAcquire(ls, unitless, nil, bounds); got != refusalKindHostLock {
		t.Fatalf("unit-less re-acquire = %q, want %q (a unit-less request is never exclusion-classed)", got, refusalKindHostLock)
	}
	named := unitless
	named.Unit = "excluded-runtime-125b"
	if got, _ := a2.hostLockAcquire(ls, named, nil, bounds); got != "" {
		t.Fatalf("a request naming its unit re-admits as the lock's own holder, got %q", got)
	}
}

// TestTheRowRecordsTheUnitAndNothingElse: the recorded-carrier contract (NEG +
// POS contrast). The lease row's role/unit column — the row-side
// classification source ("the lease's own recorded unit") — records the
// request's UNIT and nothing else: a grant naming no unit records nothing
// (store truth, not inference) and never arms the derived host lock, while the
// same request naming its unit records it and arms the lock.
func TestTheRowRecordsTheUnitAndNothingElse(t *testing.T) {
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")

	// NEG: the unit-less grant records no unit and classifies nothing.
	unitless := Request{Card: fixtureCard, Owner: "hint", Priority: 2, TTLSeconds: 300, OwnerPID: 1000}
	if res := a.Acquire(unitless); res.State != "granted" {
		t.Fatalf("unit-less acquire = %q, want granted", res.State)
	}
	row, ok, err := a.store.ownerState("hint")
	if err != nil || !ok {
		t.Fatalf("ownerState(hint): ok=%v err=%v", ok, err)
	}
	if row.role != "" {
		t.Fatalf("unit-less row recorded unit %q, want empty (the row records the request's Unit and nothing else)", row.role)
	}
	if got := a.hostLockHolder(clk.now()); got != "" {
		t.Fatalf("host lock after a unit-less grant = %q, want free (nothing recorded classifies)", got)
	}

	// POS contrast: the same request naming its unit records the unit (the
	// row-side source) and arms the derived host lock (a fresh arbiter so the
	// unit-less grant above cannot crowd the card).
	a2, clk2, _, _, hs2 := newArb(t, false)
	hs2.excluded("excluded-runtime-125b")
	named := unitless
	named.Owner, named.Unit, named.OwnerPID = "named", "excluded-runtime-125b", 1001
	if res := a2.Acquire(named); res.State != "granted" {
		t.Fatalf("unit-naming acquire = %q, want granted", res.State)
	}
	row, ok, err = a2.store.ownerState("named")
	if err != nil || !ok {
		t.Fatalf("ownerState(named): ok=%v err=%v", ok, err)
	}
	if row.role != "excluded-runtime-125b" {
		t.Fatalf("unit-naming row recorded unit %q, want %q (Unit is the recorded carrier)", row.role, "excluded-runtime-125b")
	}
	if got := a2.hostLockHolder(clk2.now()); got != "named" {
		t.Fatalf("host lock after the unit-naming grant = %q, want named (the recorded unit arms it)", got)
	}
}

// TestFlipNeverStopsTheRequestedUnit is the 2026-10-30 crash-loop regression
// pin: the resident flip must never SIGTERM a runtime to grant a request that
// cannot take the card anyway, and never stops the very unit being requested.
// Live incident: card-b-q4 jobs walking onto the card-1 flipped (killed) the live
// q6 resident every 2-4 minutes and granted nothing; the resident's own next
// job after a park lapse flipped the model it itself wanted; the reload then
// OOMed and every generation died. The flip remains exactly: swap to a
// swappable peer, swap back to the resident, or a unit-less legacy borrower
// (personaA's law).
func TestFlipNeverStopsTheRequestedUnit(t *testing.T) {
	a, clk, _, _, hs := newArb(t, false)
	c, ok := a.reg.Card(fixtureCard)
	if !ok {
		t.Fatal("fixture card must exist")
	}
	mk := func(unit string) Request {
		r := req("w", 1, 1002)
		r.Unit = unit
		return r
	}

	// (a) a unit the card cannot serve never warrants the flip.
	if a.flipWarrants(fixtureCard, mk("no-such-runtime"), nil) {
		t.Error("an unserveable unit must never stop the resident (the crash-loop class)")
	}
	// (b) the resident's own unit with nothing loaded never flips (grant it).
	if a.flipWarrants(fixtureCard, mk(c.ResidentModelKey()), nil) {
		t.Error("the resident's own unit must never stop the resident")
	}
	// (c) the resident requested while a swapped-in peer holds the card under
	// its own lease (a peer that needs one: laneUnit): the swap-TO-resident
	// flip is legitimate (the pinned TestFlipGrant case).
	hs.excluded("some-peer")
	if !a.flipWarrants(fixtureCard, mk(c.ResidentModelKey()), &holder{role: "some-peer"}) {
		t.Error("swap-back to the resident must keep the flip")
	}
	// (d) a swappable peer's request may flip; a unit-less one always may.
	if peers := c.SwappableModelKeys(); len(peers) > 0 {
		if !a.flipWarrants(fixtureCard, mk(peers[0]), nil) {
			t.Error("a swappable peer's request must keep the flip")
		}
	}
	if !a.flipWarrants(fixtureCard, mk(""), nil) {
		t.Error("a unit-less legacy borrower must keep the flip (persona-a's law)")
	}
	_ = clk
}
