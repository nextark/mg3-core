package arbiter

// heldcards_test.go: a host-RAM-excluded runtime that holds the other card too
// (operator 2026-11-14, excluded_runtime-deepseek on the card-2 and the card-1). The fixture
// card serves its resident, the excluded peer that holds nothing (the four model-family
// an excluded runtime profiles' shape) and the holding peer; the third card is the card-1
// shape: resident other.q5, peer model-other.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

const (
	holdingPeerKey = "peer.holding"
	heldResident   = "other.q5"
	heldPeer       = "model-other"
)

type heldFixture struct {
	a      *Arbiter
	clk    *fakeClock
	vr     *fakeVram
	loaded map[string]string // what the runtime plane reports each card has loaded
	unitUp string            // the excluded unit not positively stopped ("" = none)
}

func newHeldCardsArb(t *testing.T) *heldFixture {
	t.Helper()
	dir := t.TempDir()
	if raw, err := os.ReadFile(filepath.Join("regdir", "personas.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "personas.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("regdir", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var models map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &models); err != nil {
		t.Fatal(err)
	}
	facts := `"path":"/m/x.gguf","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1`
	models["models"][excludedPeerKey] = json.RawMessage(`{` + facts + `,"host_ram_exclusion":true}`)
	models["models"][holdingPeerKey] = json.RawMessage(`{` + facts + `,"host_ram_exclusion":true,"host_ram_bytes":1,"holds_cards":["` + thirdCard + `"],
		"unit":{"name":"mg3-llm-holding.service","host":"127.0.0.1","port":29097,"advertised":"holding"}}`)
	models["models"][heldResident] = json.RawMessage(`{` + facts + `}`)
	models["models"][heldPeer] = json.RawMessage(`{` + facts + `}`)
	rawModels, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(dir, "models.json"), rawModels, 0o644); err != nil {
		t.Fatal(err)
	}
	cards := `{"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 19000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "swappable_model_keys": ["` + excludedPeerKey + `", "` + holdingPeerKey + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200},
  {"uuid": "` + thirdCard + `", "bdf": "00000000:02:00.0",
   "vram_floor_mb": 30000, "resident_lane": "other.q5", "resident_model_key": "` + heldResident + `",
   "swappable_model_keys": ["` + heldPeer + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200}
]}`
	if err := os.WriteFile(filepath.Join(dir, "cards.json"), []byte(cards), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	vr := newFakeVram()
	vr.free[fixtureCard], vr.free[thirdCard] = 40000, 31000
	a, err := NewWithDeps(reg, []string{fixtureCard, thirdCard}, nil, newFakeLiveness(), vr, newRegistryHostram(reg), "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	f := &heldFixture{a: a, clk: newClock(), vr: vr, loaded: map[string]string{}}
	a.clockOver = f.clk.now
	a.SetLoadedRuntimeReporter(func(card string) string { return f.loaded[card] })
	a.SetResidencyReporter(func(card string) bool { return f.loaded[card] != "" })
	a.SetExcludedResidencyProbe(func() (string, error) { return f.unitUp, nil })
	return f
}

// grantHolding runs the holding peer's admission to its grant on an empty third
// card and reports the unit up, as the plane does once it starts.
func (f *heldFixture) grantHolding(t *testing.T, prio int) {
	t.Helper()
	if res := f.a.Acquire(reqUnit(fixtureCard, "deep", holdingPeerKey, prio, 1000)); res.State != "granted" {
		t.Fatalf("the holding runtime on an empty held card = %q (%+v), want granted", res.State, res.Refusal)
	}
	f.loaded[fixtureCard], f.unitUp = holdingPeerKey, holdingPeerKey
}

func refusedFor(t *testing.T, what string, res Result, why string, f *heldFixture, req Request) {
	t.Helper()
	if res.State != refusalKindHostLock {
		t.Fatalf("%s = %q, want %q", what, res.State, refusalKindHostLock)
	}
	if got := f.a.managedOutcome[req.Card+"|"+req.Owner+"|"+req.JobID]; req.Unit != "" && !strings.Contains(got, why) {
		t.Fatalf("%s: journal outcome %q, want it to name %q", what, got, why)
	}
}

func TestTheHeldCardsLoadedLLMIsStoppedNotSpared(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 4, 1000)

	first := f.a.Acquire(deep)
	refusedFor(t, "the holding runtime over a loaded held card", first, "held_card_loaded="+thirdCard, f, deep)
	g := first.Grant
	if g == nil || g.Decision != wire.RuntimeDecisionStop || g.Entry != thirdCard || g.Runtime != heldResident || g.ExpiresAt <= 0 {
		t.Fatalf("the refusal must carry a live stop of the held card's resident, got %+v", g)
	}

	// Until the stop lands the loaded LLM is not spared: its own next job
	// (equal priority, riding it) waits too, since the runtime is owed the card.
	llm := reqUnit(thirdCard, "llm", heldResident, 4, 1001)
	if res := f.a.Acquire(llm); res.State == "granted" {
		t.Fatalf("an equal job on the held card must not keep it from the waiting runtime")
	}

	f.loaded[thirdCard] = "" // the stop landed
	if res := f.a.Acquire(deep); res.State != "granted" {
		t.Fatalf("the retry over an emptied held card = %q (%+v), want granted", res.State, res.Refusal)
	}
}

func TestTheHeldCardWaitsForItsVRAMFloor(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.vr.free[thirdCard] = 20000 // below its 30000 floor: something still holds VRAM
	deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 4, 1000)
	res := f.a.Acquire(deep)
	refusedFor(t, "the holding runtime under the held card's floor", res, "held_card_vram="+thirdCard, f, deep)
	if res.Grant != nil {
		t.Fatalf("an unproven floor stops nothing, got %+v", res.Grant)
	}
}

func TestNothingRunsOnAHeldCardWhileTheRuntimeLives(t *testing.T) {
	t.Parallel()
	for name, req := range map[string]Request{
		"the LLM it has loaded":  reqUnit(thirdCard, "llm", heldResident, 1, 1001),
		"a load on the card":     reqUnit(thirdCard, "swap", heldPeer, 1, 1001),
		"an external renderer":   borrowerOn(thirdCard, "render", 1, 1001),
		"the runtime's own card": reqUnit(fixtureCard, "res", "model-coding", 1, 1001),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHeldCardsArb(t)
			f.grantHolding(t, 4)
			f.loaded[thirdCard] = heldResident // even a report of the LLM loaded spares nothing
			if res := f.a.Acquire(req); res.State != refusalKindHostLock {
				t.Fatalf("%s while the holding runtime lives = %q, want %q", name, res.State, refusalKindHostLock)
			}
		})
	}
}

func TestNothingRunsOnAHeldCardUntilTheUnitIsPositivelyStopped(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.grantHolding(t, 4)
	if res := f.a.Release(Request{Owner: "deep"}); res.State != "released" {
		t.Fatalf("release = %q", res.State)
	}
	f.loaded[thirdCard] = heldResident
	llm := reqUnit(thirdCard, "llm", heldResident, 2, 1001)
	res := f.a.Acquire(llm)
	refusedFor(t, "the held card's LLM while the unit is still up", res, "excluded_loaded="+holdingPeerKey, f, llm)

	f.unitUp, f.loaded[fixtureCard] = "", ""
	if res := f.a.Acquire(llm); res.State != "granted" {
		t.Fatalf("the held card once the unit is stopped = %q (%+v), want granted", res.State, res.Refusal)
	}
}

func TestTheRuntimeWaitsWhileAStrongerLeaseHoldsTheHeldCard(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	llm := reqUnit(thirdCard, "llm", heldResident, 1, 1001)
	if res := f.a.Acquire(llm); res.State != "granted" {
		t.Fatalf("the P1 job on the held card = %q", res.State)
	}
	deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 2, 1000)
	res := f.a.Acquire(deep)
	refusedFor(t, "the holding runtime beside a live P1 lease", res, "held_card_leased="+thirdCard+":llm", f, deep)
	if res.Grant != nil {
		t.Fatalf("a held card under a live lease is never stopped, got %+v", res.Grant)
	}
	if r := f.a.Renew(llm); r.State != "renewed" || r.Yielded {
		t.Fatalf("the stronger lease must not yield to the weaker runtime, got %q yield=%v", r.State, r.Yielded)
	}
	// A stronger job arriving on the held card still takes it; a weaker one waits.
	if res := f.a.Acquire(reqUnit(thirdCard, "p1", heldResident, 1, 1002)); res.State == refusalKindHostLock {
		t.Fatalf("a stronger job on the held card must not wait for the weaker runtime")
	}
	// While the stronger lease holds the held card the runtime's claim is not
	// ready (claimReady, 2026-11-14): a weaker job there waits on the card's
	// own holder, not on the claim. Until 2026-11-14 this asserted
	// held_card_owed; the job waits either way.
	weak := reqUnit(thirdCard, "p3", heldResident, 3, 1002)
	if res := f.a.Acquire(weak); res.State == "granted" {
		t.Fatalf("a weaker job on the held card under a P1 lease must wait, got %q", res.State)
	}
}

func TestTheHeldCardsHolderYieldsByPriority(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		holderPrio int
		parked     bool
		yield      bool
	}{
		"a weaker running job":    {3, false, true},
		"an equal running job":    {2, false, false},
		"an equal parked lease":   {2, true, true},
		"a stronger parked lease": {1, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHeldCardsArb(t)
			f.loaded[thirdCard] = heldResident
			llm := reqUnit(thirdCard, "llm", heldResident, tc.holderPrio, 1001)
			if res := f.a.Acquire(llm); res.State != "granted" {
				t.Fatalf("the job on the held card = %q", res.State)
			}
			deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 2, 1000)
			if res := f.a.Acquire(deep); res.State != refusalKindHostLock {
				t.Fatalf("the holding runtime = %q, want %q", res.State, refusalKindHostLock)
			}
			renew := llm
			if tc.parked {
				renew.JobID = "" // a park renews naming no job
				f.a.idleSince = map[string]time.Time{"llm": f.clk.now().Add(-time.Minute)}
			}
			r := f.a.Renew(renew)
			if r.State != "renewed" || r.Yielded != tc.yield {
				t.Fatalf("renew = %q yield=%v, want yield=%v", r.State, r.Yielded, tc.yield)
			}
			if tc.yield && r.YieldReason != "host_ram_priority" {
				t.Fatalf("yield reason = %q, want host_ram_priority", r.YieldReason)
			}
		})
	}
}

func TestTheHeldCardRestoresAfterTheRuntimeEnds(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 4, 1000)
	_ = f.a.Acquire(deep) // ships the held card's stop
	f.loaded[thirdCard] = ""
	f.grantHolding(t, 4)

	restoresHeld := func() bool {
		for _, g := range f.a.ReapSweep() {
			if g.Entry == thirdCard {
				if g.Decision != wire.RuntimeDecisionStart || g.Runtime != heldResident || g.JobID != "" {
					t.Fatalf("the held card's restore must be its resident's on-demand start, got %+v", g)
				}
				return true
			}
		}
		return false
	}
	f.clk.advance(2 * time.Minute) // past every restore grace
	if restoresHeld() {
		t.Fatalf("the held card restored while the runtime's lease lives")
	}
	if res := f.a.Release(Request{Owner: "deep"}); res.State != "released" {
		t.Fatalf("release = %q", res.State)
	}
	f.clk.advance(2 * time.Minute)
	if restoresHeld() {
		t.Fatalf("the held card restored while the runtime's unit is not positively stopped")
	}
	f.unitUp, f.loaded[fixtureCard] = "", ""
	if !restoresHeld() {
		t.Fatalf("the held card's resident must restore once the runtime is gone")
	}
}

func TestARuntimeWithoutHeldCardsStillLeavesTheOtherCardAlone(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	res := f.a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 4, 1000))
	if res.State != "granted" {
		t.Fatalf("the non-holding runtime beside the loaded LLM = %q (%+v), want granted", res.State, res.Refusal)
	}
	if res.Grant != nil && res.Grant.Entry == thirdCard {
		t.Fatalf("the non-holding runtime must not touch the other card, got %+v", res.Grant)
	}
	f.loaded[fixtureCard], f.unitUp = excludedPeerKey, excludedPeerKey
	if res := f.a.Acquire(reqUnit(thirdCard, "llm", heldResident, 2, 1001)); res.State != "granted" {
		t.Fatalf("the loaded LLM beside the non-holding runtime = %q, want granted (spared)", res.State)
	}
	if res := f.a.Acquire(reqUnit(thirdCard, "swap", heldPeer, 1, 1002)); res.State != refusalKindHostLock {
		t.Fatalf("a load beside the non-holding runtime = %q, want %q", res.State, refusalKindHostLock)
	}
}

// The four model-family profiles' spare survives an unreadable residency as before: a
// live lease of a runtime that holds nothing proves the unit up is that one.
// With no lease, an unknown unit may be the holding one, so the held card waits.
func TestAnUnreadableResidencySparesTheHeldCardOnlyBesideANonHoldingLease(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	f.a.SetExcludedResidencyProbe(func() (string, error) { return "", errors.New("no systemd") })
	if res := f.a.Acquire(reqUnit(thirdCard, "llm0", heldResident, 2, 1001)); res.State != refusalKindHostLock {
		t.Fatalf("the held card's LLM with no lease and unknown residency = %q, want %q", res.State, refusalKindHostLock)
	}
	if res := f.a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 4, 1000)); res.State != "granted" {
		t.Fatalf("the non-holding runtime = %q", res.State)
	}
	if res := f.a.Acquire(reqUnit(thirdCard, "llm", heldResident, 2, 1001)); res.State != "granted" {
		t.Fatalf("the loaded LLM beside a non-holding lease under unknown residency = %q, want granted", res.State)
	}
}

// A waiting two-card claim does not leave its own card cold (operator
// 2026-11-14, 18:4x: `excluded_runtime-deepseek` waited for the card-1 under other work
// while the empty card-2 refused 31 Persona-A P2 claims). While the held card is
// busy with work the claim cannot take (here an equal P1 job, running), the
// claim's own card serves a render; once the held card empties the claim is
// owed both again: the render yields at its boundary and no new render starts.
func TestAWaitingTwoCardClaimDoesNotLeaveItsOwnCardCold(t *testing.T) {
	t.Parallel()
	f := newHeldCardsArb(t)
	f.loaded[thirdCard] = heldResident
	llm := reqUnit(thirdCard, "llm", heldResident, 1, 1001)
	if res := f.a.Acquire(llm); res.State != "granted" {
		t.Fatalf("the P1 job on the held card = %q", res.State)
	}
	deep := reqUnit(fixtureCard, "deep", holdingPeerKey, 1, 1000)
	refusedFor(t, "the two-card runtime beside a running P1 job", f.a.Acquire(deep), "held_card_leased="+thirdCard+":llm", f, deep)

	render := Request{Card: fixtureCard, Owner: "gpu-persona-a-aaaaaaaaaaaa", Priority: 2, TTLSeconds: 900,
		OwnerPID: 1002, JobID: "r1", Reason: "render"}
	if res := f.a.Acquire(render); res.State != "granted" {
		t.Fatalf("a render on the claim's own empty card while the held card is busy = %q (%+v), want granted", res.State, res.Refusal)
	}

	// The held card empties: the claim is ready, the render finishes its job
	// and yields, and the next render waits.
	if res := f.a.Release(llm); res.State != "released" {
		t.Fatalf("release = %q", res.State)
	}
	f.loaded[thirdCard] = ""
	next := render
	next.JobID = "r2"
	if r := f.a.Renew(next); !r.Yielded {
		t.Fatalf("the render's boundary once the claim is ready must yield, got %+v", r)
	}
	other := Request{Card: fixtureCard, Owner: "gpu-persona-a-bbbbbbbbbbbb", Priority: 2, TTLSeconds: 900,
		OwnerPID: 1001, JobID: "r3", Reason: "render"}
	if res := f.a.Acquire(other); res.State == "granted" {
		t.Fatalf("a new render past the ready P1 claim must wait, got granted")
	}
}
