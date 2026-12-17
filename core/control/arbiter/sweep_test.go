package arbiter

// The periodic reaper sweep (G1) — the steady-state twin of the startup
// orphan recovery: a stale holder with ZERO incoming traffic is reaped by the
// 30s sweep (2026-10-30's exact scenario: lease rows sat expired > 1h while
// the switch/cold-start refusals hot-looped against them; the port's reap
// logic ran only on the request path).

import (
	"testing"
	"time"
)

// seedStaleHolder plants one holder row on the fixture card (the shared
// seedReleasedFlipHolder plants an active live row; this plants the stale
// shapes tonight left behind).
func seedStaleHolder(t *testing.T, a *Arbiter, clk *fakeClock, id string, age, ttl time.Duration, startTicks int64) {
	t.Helper()
	h := &holder{
		id: id, role: "model-coding", priority: 3, card: fixtureCard,
		phase:             LeasePhaseActive,
		jobID:             "job-" + id,
		start:             clk.now().Add(-age),
		expiry:            clk.now().Add(ttl),
		lastHB:            clk.now().Add(-age),
		claimedPID:        1000,
		claimedStartTicks: startTicks,
		livePID:           1000,
		liveStartTicks:    startTicks,
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

// TestReapSweepReapsStaleRowsWithoutTraffic is acceptance (a): the exact
// stale-row scenario from tonight — a holder EXPIRED well past its TTL and a
// holder whose owner identity no longer matches — reaped within one sweep
// interval (30s) with ZERO incoming traffic, while a healthy live holder is
// never touched.
func TestReapSweepReapsStaleRowsWithoutTraffic(t *testing.T) {
	if ReapInterval != 30*time.Second {
		t.Fatalf("reaper cadence = %v, want the original's 30s (study rec. row 11)", ReapInterval)
	}
	a, clk, _, _, _ := newArb(t, false)

	// Tonight's shapes: expired >1h (the TTL is the first-class death
	// criterion) and a dead-owner identity (start-ticks no longer matching).
	seedStaleHolder(t, a, clk, "expired", 2*time.Hour, -time.Hour, 999)
	seedStaleHolder(t, a, clk, "deadowner", time.Hour, time.Hour, 777) // 1000's real start is 999
	// The healthy control: a live holder within its TTL.
	seedStaleHolder(t, a, clk, "live", time.Minute, 30*time.Minute, 999)

	if rows, err := a.store.holdersOnCard(fixtureCard); err != nil || len(rows) != 3 {
		t.Fatalf("seeded rows = %d (%v), want 3", len(rows), err)
	}

	// ZERO traffic: no Acquire, no Renew — only the sweep tick at +30s.
	clk.advance(ReapInterval)
	_ = a.ReapSweep()

	rows, err := a.store.holdersOnCard(fixtureCard)
	if err != nil {
		t.Fatalf("holdersOnCard: %v", err)
	}
	names := map[string]bool{}
	for _, r := range rows {
		names[r.ownerID] = true
	}
	if names["expired"] {
		t.Errorf("the >1h-expired holder survived the sweep with zero traffic (tonight's stall)")
	}
	if names["deadowner"] {
		t.Errorf("the dead-owner holder survived the sweep with zero traffic")
	}
	if !names["live"] {
		t.Errorf("the healthy live holder was reaped — the sweep must never touch live work")
	}
}

// TestResidentBusyProof pins the cold gate's residency busy-proof (G4): a
// card occupied by its loaded resident reads proven busy; without residency
// there is no proof (never a guess).
func TestResidentBusyProof(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if got := a.ResidentBusyProof(fixtureCard); got != "" {
		t.Fatalf("no resident armed/reported: proof = %q, want empty", got)
	}
	a.armResident(fixtureCard)
	got := a.ResidentBusyProof(fixtureCard)
	if got == "" {
		t.Fatalf("an armed resident must read proven busy (the idle-resident cold-gate fix)")
	}
}

// TestAbandonedIdleHolderReapedAfterFence is the G2 acceptance: a LIVE
// holder (fresh heartbeat, proven identity, within TTL) with no backed GPU
// work for 420s is ABANDONED — the sweep reaps it ("a worker stuck between
// jobs with a live process but no GPU work pins the card to TTL" — the fence
// bounds the dead time from 1800s to 420s), while observed work (a renewal
// naming its backed job) clears the countdown and keeps the holder. The
// first idle observation anchors (never reap blind — the original's
// _abandoned legacy rule).
func TestAbandonedIdleHolderReapedAfterFence(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	// Live + within TTL (fresh heartbeat, matching identity): NOT dead by any
	// other rule — only the abandoned-idle fence applies.
	seedStaleHolder(t, a, clk, "idle", time.Minute, 30*time.Minute, 999)

	// The first idle observation anchors the countdown.
	clk.advance(ReapInterval)
	_ = a.ReapSweep()
	if rows, _ := a.store.holdersOnCard(fixtureCard); len(rows) != 1 {
		t.Fatalf("the holder was reaped on its FIRST idle observation — the countdown must anchor (never reap blind)")
	}

	// Work arrives (the renewal names its backed job): the countdown clears.
	clk.advance(3 * defaultAbandonedIdleSecs)
	if res := a.Renew(req("idle", 3, 1000)); res.State != "renewed" {
		t.Fatalf("renew = %q, want renewed", res.State)
	}
	_ = a.ReapSweep()
	if rows, _ := a.store.holdersOnCard(fixtureCard); len(rows) != 1 {
		t.Fatalf("the holder was reaped despite observed work (the activity must clear the countdown)")
	}

	// 420s+ of idleness with no work: abandoned — reaped.
	clk.advance(defaultAbandonedIdleSecs + time.Second)
	_ = a.ReapSweep()
	if rows, _ := a.store.holdersOnCard(fixtureCard); len(rows) != 0 {
		t.Fatalf("a live-process/no-work holder survived past the %v abandoned-idle fence (tonight's TTL pin)", defaultAbandonedIdleSecs)
	}
}
