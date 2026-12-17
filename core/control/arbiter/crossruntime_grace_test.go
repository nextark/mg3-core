package arbiter

// The cross-runtime handoff grace (operator 2026-12-09, watched live on the
// card-2): "model-s / model-1 is crossmodel, cross runtime — especially on the
// card-2 this is very costly since it is connected via oculink ie pciex4; this
// should require a grace period high enough to justify it ... the same should
// apply to any cross runtime".
//
// The failure (2026-12-09 00:28): a P1 coder turn ended on the card-2's hot
// model-s resident with a tool follow-up pending; 3 s later an EQUAL-priority
// P1 model-1 job flipped the resident (the flip cool-off bars only STRICTLY
// weaker requesters, and the queue's crossModelP1Grace guards ranking only —
// the card-2's 81 s OCuLink reload was paid twice, and the follow-up that
// landed 21 s after its turn end — just over the 20 s tool gap — waited 85 s
// and reloaded back for 67 s). The grace belongs at the flip gate: the layer
// that decides who may stop the loaded runtime.
//
// These tests pin the gate: an equal-priority cross-runtime flip waits out the
// card's cool-off window; a strictly stronger one switches at once; the
// loaded runtime's own work and an external borrower are never held by it;
// and the window is the card's flip_cooloff_secs (never zeroed by an absent
// knob).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// peerCardsJSON renders a regdir-shape cards.json whose fixture card carries a
// swappable peer (the card-2 shape: resident model-coding + peer peer.model) plus
// the given extra knob fields.
func peerCardsJSON(knobs string) string {
	return `{"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "swappable_model_keys": ["model-coding", "peer.model"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 120, "min_ttl_secs": 30, "max_ttl_secs": 7200` + knobs + `}
]}`
}

// newPeerArb builds an Arbiter over a temp-dir registry whose cards.json is
// peerCardsJSON(knobs), with the shared fakes and a clock at now.
func newPeerArb(t *testing.T, knobs string, now time.Time) (*Arbiter, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"models.json", "personas.json"} {
		raw, err := os.ReadFile(filepath.Join("regdir", name))
		if err != nil {
			t.Fatalf("read regdir/%s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(peerCardsJSON(knobs)), 0o644); err != nil {
		t.Fatalf("write cards.json: %v", err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// The peer is host-RAM-excluded, the real card-b-model-1 shape: laneUnit keeps
	// an excluded unit distinct from the resident lane, so the peer request
	// takes the flip path instead of warm-adopting the resident.
	hs := newFakeHostram()
	hs.excluded("peer.model")
	a, err := NewWithDeps(reg, []string{fixtureCard}, nil, newFakeLiveness(), newFakeVram(), hs, "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	clk := &fakeClock{t: now}
	a.clockOver = clk.now
	return a, clk
}

// reqPeer builds a managed Request for the peer unit on the fixture card.
func reqPeer(owner string, prio, pid int) Request {
	r := req(owner, prio, pid)
	r.Unit = "peer.model"
	return r
}

// reqResident builds a managed Request for the resident unit on the fixture
// card (the loaded runtime's own work).
func reqResident(owner string, prio, pid int) Request {
	r := req(owner, prio, pid)
	r.Unit = "model-coding"
	return r
}

// TestEqualPriorityCrossRuntimeFlipWaitsTheGrace is the operator's acceptance
// case: the loaded runtime (model-coding) served an interactive turn; an
// EQUAL-priority managed request for a different runtime (peer.model) that
// would flip the card is refused busy — no stop — inside the card's
// flip_cooloff_secs window, and its claim stands (INV-arbiter-11).
//
// The fixture's P1 coder turn is granted and RELEASED first (the hotCard
// shape): the release is the end of model demand, so the flip cool-off's
// strictly-weaker rule does not fire at P1 — only the cross-runtime grace,
// the new gate, holds the equal-priority peer. The loaded runtime's OWN
// follow-up (an adopt) is never held by the grace. The bounded lapse — the
// flip SHIPS past the window — is TestCrossRuntimeGraceLapseLetsFlipShip.
func TestEqualPriorityCrossRuntimeFlipWaitsTheGrace(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000 // the resident holds the VRAM
	// The loaded runtime served an interactive turn: grant + release (the
	// anchor, exactly the live shape — the turn ended, its follow-up pending).
	coder := reqResident("slot-coder", 1, 1000)
	if res := a.Acquire(coder); res.State != "granted" {
		t.Fatalf("the P1 coder turn = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	if res := a.Release(coder); res.State != "released" {
		t.Fatalf("release the P1 turn = %+v", res)
	}
	clk.advance(5 * time.Second)

	// The equal-priority cross-runtime flip inside the window: busy, no stop.
	res := a.Acquire(reqPeer("slot-peer", 1, 1001))
	if res.State != "busy" || res.Grant != nil || res.Refusal == nil ||
		!strings.HasPrefix(res.Refusal.Message, "cross-runtime grace") {
		t.Fatalf("the equal-priority cross-runtime flip inside the grace = %q refusal=%+v grant=%+v, want the grace busy",
			res.State, res.Refusal, res.Grant)
	}
	if res.Rule != "release=cross_runtime_grace" {
		t.Fatalf("the grace refusal's rule = %q, want release=cross_runtime_grace", res.Rule)
	}
	// INV-arbiter-11: the grace is a wait like any refusal — the peer's claim
	// stands, never a drop.
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), a.claimFresh(fixtureCard))
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	found := false
	for _, c := range claims {
		if c.OwnerID == "slot-peer" && !c.Withdrawn {
			found = true
		}
	}
	if !found {
		t.Fatalf("the grace-refused peer's claim does not stand (claims=%+v), want it standing", claims)
	}

	// The loaded runtime's OWN work is never held by the grace: it adopts.
	res = a.Acquire(reqResident("slot-coder2", 1, 1002))
	if res.State != "granted" || len(res.StoppedUnits) != 0 {
		t.Fatalf("the loaded runtime's own adopt inside the grace = %q refusal=%+v stopped=%v, want granted with no stop",
			res.State, res.Refusal, res.StoppedUnits)
	}
}

// TestCrossRuntimeGraceLapseLetsFlipShip is the bounded-lapse half of the
// acceptance case: on a CLEAN card (no holder rows, resident armed and hot),
// an equal-priority cross-runtime flip is refused busy inside the window and
// SHIPS (the resident's stop) past it — the grace is a bounded wait, never a
// park.
func TestCrossRuntimeGraceLapseLetsFlipShip(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000 // the resident holds the VRAM
	// The loaded runtime served interactive activity (the anchor).
	a.noteResidentActivity(fixtureCard, "model-coding", "job-coder", 1, clk.now())
	clk.advance(5 * time.Second)

	// Inside the window: the equal-priority flip is refused busy.
	if res := a.Acquire(reqPeer("slot-peer", 1, 1001)); res.State != "busy" ||
		res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "cross-runtime grace") {
		t.Fatalf("the equal-priority cross-runtime flip inside the grace = %q refusal=%+v, want the grace busy",
			res.State, res.Refusal)
	}

	// The refused peer's standing claim keeps the card's demand pressure up
	// while it is fresh: re-asking inside the freshness window stays busy (the
	// anti-thrash: a peer that keeps asking keeps the incumbent's model in
	// demand). Past the window the claim ages out (INV-arbiter-11), the demand
	// pressure clears, and the flip ships — the card stops the resident for it.
	if res := a.Acquire(reqPeer("slot-peer", 1, 1001)); res.State != "busy" {
		t.Fatalf("the peer's fresh re-ask = %q refusal=%+v, want busy while its claim stands",
			res.State, res.Refusal)
	}
	clk.advance(a.claimFresh(fixtureCard) + a.cardFlipCooloff(fixtureCard))
	res := a.Acquire(reqPeer("slot-peer", 1, 1001))
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the equal-priority cross-runtime flip past the grace = %q refusal=%+v grant=%+v, want the resident's stop",
			res.State, res.Refusal, res.Grant)
	}
}

// TestStrongerCrossRuntimeDemandSwitchesAtOnce is the model-switch economy's
// guard: a STRICTLY stronger requester is never held by the cross-runtime
// grace — it flips at once, exactly as before the grace.
func TestStrongerCrossRuntimeDemandSwitchesAtOnce(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	vr := a.vram.(*fakeVram)
	vr.free[fixtureCard] = 20000 // the resident holds the VRAM
	// The loaded runtime served interactive activity at P2 (the anchor).
	a.noteResidentActivity(fixtureCard, "model-coding", "job-coder", 2, clk.now())
	clk.advance(5 * time.Second)

	// A P1 (strictly stronger than the P2 anchor; bands count DOWN) cross-
	// runtime flip ships at once.
	res := a.Acquire(reqPeer("slot-peer", 1, 1001))
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the strictly stronger cross-runtime flip = %q refusal=%+v grant=%+v, want the resident's stop at once",
			res.State, res.Refusal, res.Grant)
	}
}

// TestExternalBorrowerKeepsTheFlipCooloff is the personaA's-law guard: a
// unit-less external borrower is never held by the cross-runtime grace (it
// names no runtime to compare); the flip cool-off above owns that case. The
// fixture anchors the loaded runtime's P1 activity and lets the cool-off
// window LAPSE, so the P2 external borrower (strictly weaker) passes both
// gates and the flip ships — the grace adds nothing on top of it.
func TestExternalBorrowerKeepsTheFlipCooloff(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	// The LOADED runtime's own interactive activity (a coder turn).
	a.noteResidentActivity(fixtureCard, "model-coding", "job-coder", 1, clk.now())
	// Lapse past the cool-off window: the strictly-weaker cool-off no longer
	// stands, and the cross-runtime grace does not apply to a unit-less
	// borrower either way.
	clk.advance(a.cardFlipCooloff(fixtureCard) + 5*time.Second)

	// The external borrower past the cool-off: the flip ships — the
	// cross-runtime grace does not hold it (it names no unit).
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	res := a.Acquire(ext)
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the external borrower past the cool-off = %q refusal=%+v grant=%+v, want the resident's stop",
			res.State, res.Refusal, res.Grant)
	}
}

// TestCrossRuntimeGraceNeverZeroesOnAbsentKnob pins the defaulting contract:
// a card with NO flip_cooloff_secs reads the compiled 120 s default — the
// grace never silently zeroes (the graceknobs contract, extended to this gate).
func TestCrossRuntimeGraceNeverZeroesOnAbsentKnob(t *testing.T) {
	t.Parallel()
	a, clk := newPeerArb(t, "", newClock().now())
	a.SetCoderTurnReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return "model-coding" })
	a.armResident(fixtureCard)
	a.noteResidentActivity(fixtureCard, "model-coding", "job-coder", 1, clk.now())
	clk.advance(5 * time.Second)

	if got := a.cardFlipCooloff(fixtureCard); got != 120*time.Second {
		t.Fatalf("the absent-knob cool-off = %v, want the compiled 120 s default", got)
	}
	until := a.crossRuntimeGrace(fixtureCard, reqPeer("slot-peer", 1, 1001), clk.now())
	if until.IsZero() {
		t.Fatalf("the cross-runtime grace on an absent knob lapsed, want the compiled 120 s window standing")
	}
	if rem := until.Sub(clk.now()); rem <= 100*time.Second {
		t.Fatalf("the cross-runtime grace remaining = %v, want ~115 s (the 120 s window minus 5 s)", rem)
	}
}
