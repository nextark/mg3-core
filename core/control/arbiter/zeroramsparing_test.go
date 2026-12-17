package arbiter

// zeroramsparing_test.go: the zero-RAM managed spare (operator ruling
// 2026-12-04: "model-1 does not require RAM afaik" — a managed unit declaring
// host_ram_bytes: 0 runs beside a live host-RAM exclusion on a card the
// exclusion neither serves nor holds; INV-arbiter-12's blanket rule must not
// refuse it). The fixture is the two-card host with every runtime declared and
// the probe faked (the ledger fixture's shape), plus one managed unit:
// zeroRAMKey, swappable on both cards, declaring `zero`. The live exclusion is
// the peer's lease on the fixture card (the an excluded runtime shape: an excluded lease on
// ONE card, the other card free).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

const zeroRAMKey = "peer.zero"

// newZeroRAMArb builds the two-card host (the ledger fixture's shape) with one
// extra managed unit: zeroRAMKey declares `zero` host RAM (0 = the model-1
// shape) and is swappable on both cards. holdPeerHoldsThirdCard makes the
// excluded peer hold the third card besides its own (the held-cards fact).
func newZeroRAMArb(t *testing.T, host string, zero int64, holdPeerHoldsThirdCard bool) *ledgerFixture {
	t.Helper()
	dir := t.TempDir()
	if raw, err := os.ReadFile(filepath.Join("regdir", "personas.json")); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(dir, "personas.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	facts := `"path":"/m/x.gguf","quantization":"Q","context":1,"kv_type":"K","mtp":false,"vision":false,"size_bytes":1`
	port := 29100
	model := func(key string, bytes int64, extra string) string {
		port++
		return `"` + key + `":{` + facts + extra + `,"host_ram_bytes":` + sprintf("%d", bytes) +
			`,"unit":{"name":"` + ledgerUnit(key) + `","host":"127.0.0.1","port":` + sprintf("%d", port) + `,"advertised":"` + key + `"}}`
	}
	peerExtra := `,"host_ram_exclusion":true`
	if holdPeerHoldsThirdCard {
		peerExtra += `,"holds_cards":["` + thirdCard + `"]`
	}
	models := `{"models":{` + strings.Join([]string{
		model("model-coding", 12*gib, ""),
		model(excludedPeerKey, 34*gib, peerExtra),
		model(holdingPeerKey, 44*gib, `,"host_ram_exclusion":true,"holds_cards":["`+thirdCard+`"]`),
		model(heldResident, 35*gib/2, ""),
		model(zeroRAMKey, zero, ""),
	}, ",") + `}}`
	cards := `{` + host + `"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 19000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "swappable_model_keys": ["` + excludedPeerKey + `", "` + holdingPeerKey + `", "` + zeroRAMKey + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200},
  {"uuid": "` + thirdCard + `", "bdf": "00000000:02:00.0",
   "vram_floor_mb": 1000, "resident_lane": "other.q5", "resident_model_key": "` + heldResident + `",
   "swappable_model_keys": ["` + zeroRAMKey + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200}
]}`
	for name, body := range map[string]string{"models.json": models, "cards.json": cards} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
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
	f := &ledgerFixture{a: a, clk: newClock(), loaded: map[string]string{}, availOK: true, anon: map[string]int64{}}
	a.clockOver = f.clk.now
	a.SetLoadedRuntimeReporter(func(card string) string { return f.loaded[card] })
	a.SetResidencyReporter(func(card string) bool { return f.loaded[card] != "" })
	a.SetExcludedResidencyProbe(func() (string, error) { return f.unitUp, nil })
	a.SetExternalEviction(func() (bool, error) { return f.extUp, nil }, func() {})
	a.SetHostRAMProbe(HostRAMProbe{
		Available: func() (int64, error) {
			if !f.availOK {
				return 0, errProbe
			}
			return f.avail, nil
		},
		Anon: func(unit string) (int64, error) {
			if n, ok := f.anon[unit]; ok {
				return n, nil
			}
			return 0, errProbe
		},
		ExternalAnon: func() (int64, error) { return f.extAnon, nil },
	})
	return f
}

// grantPeerLease arms the live exclusion: the excluded peer's lease on the
// fixture card, held and reported loaded (the an excluded runtime shape: one card holds the
// exclusion, the other card is free and serves the zero-RAM unit).
func grantPeerLease(t *testing.T, f *ledgerFixture) {
	t.Helper()
	if res := f.a.Acquire(reqUnit(fixtureCard, "peer", excludedPeerKey, 2, 1000)); res.State != "granted" {
		t.Fatalf("the peer's lease on a free host = %q (%+v), want granted", res.State, res.Refusal)
	}
	f.loaded[fixtureCard], f.unitUp = excludedPeerKey, excludedPeerKey
	f.anon[ledgerUnit(excludedPeerKey)] = 31 * gib
}

// A zero-declaration managed unit runs beside the live exclusion on a card the
// exclusion neither serves nor holds (the model-1 case: a an excluded runtime-class lease on
// the card-1 must not refuse the card-2's zero-RAM resident).
func TestAZeroDeclarationRunsBesideTheExclusionOnAnotherCard(t *testing.T) {
	t.Parallel()
	f := newZeroRAMArb(t, reserve4, 0, false)
	f.avail = 55 * gib
	grantPeerLease(t, f)

	res := f.a.Acquire(reqUnit(thirdCard, "az", zeroRAMKey, 2, 1001))
	if res.State != "granted" {
		t.Fatalf("a zero-RAM unit beside the exclusion on the other card = %q (%+v), want granted", res.State, res.Refusal)
	}
	if f.a.hostLockHolder(f.clk.now()) != "peer" {
		t.Fatalf("the exclusion must still hold the host lock after the spare grant")
	}
	if got := f.a.managedOutcome[thirdCard+"|az|job-az"]; got != "" {
		t.Fatalf("a granted spare must leave no refusal residue, got %q", got)
	}
}

// A non-zero declaration keeps INV-arbiter-12's blanket rule: the same request
// with a declared need is refused by the blanket, named (the deferred "by fit"
// ruling is its own packet).
func TestANonZeroDeclarationKeepsTheBlanketBesideTheExclusion(t *testing.T) {
	t.Parallel()
	f := newZeroRAMArb(t, reserve4, 4*gib, false)
	f.avail = 55 * gib
	grantPeerLease(t, f)

	req := reqUnit(thirdCard, "az", zeroRAMKey, 2, 1001)
	hostLockWhy(t, f, req, f.a.Acquire(req), "held_by=peer")
}

// The zero-RAM spare is not spared on the exclusion's own entry card: the
// blanket rule stands there (hostLockSpares' rule).
func TestAZeroDeclarationIsNotSparedOnTheExclusionsOwnCard(t *testing.T) {
	t.Parallel()
	f := newZeroRAMArb(t, reserve4, 0, false)
	f.avail = 55 * gib
	grantPeerLease(t, f)

	req := reqUnit(fixtureCard, "az", zeroRAMKey, 2, 1001)
	hostLockWhy(t, f, req, f.a.Acquire(req), "held_by=peer")
}

// A zero-RAM unit is not spared on a card an excluded runtime holds besides its
// own (heldcards.go): the card is that runtime's while its lease lives.
func TestAZeroDeclarationIsNotSparedOnAHeldCard(t *testing.T) {
	t.Parallel()
	f := newZeroRAMArb(t, reserve4, 0, true)
	f.avail = 55 * gib
	grantPeerLease(t, f)

	// The third card is a held card of the live exclusion (the fixture's
	// holds_cards fact): heldCardHolder names the peer's lease.
	req := reqUnit(thirdCard, "az", zeroRAMKey, 2, 1001)
	hostLockWhy(t, f, req, f.a.Acquire(req), "held_by=peer")
}

// The spare's line names a decision: one per grant it lets take the card,
// never one per ask the card's own rules then refuse (the hostLockSpares
// discipline, extended to the zero-RAM spare).
func TestTheZeroRAMSpareIsOneLinePerGrant(t *testing.T) {
	t.Parallel()
	f := newZeroRAMArb(t, reserve4, 0, false)
	f.avail = 55 * gib
	grantPeerLease(t, f)
	lines := traced(f.a)

	first := reqUnit(thirdCard, "az-1", zeroRAMKey, 2, 1001)
	if res := f.a.Acquire(first); res.State != "granted" {
		t.Fatalf("the first zero-RAM grant beside the exclusion = %q (%+v), want granted", res.State, res.Refusal)
	}
	// A second ask behind the first's live lease: the card's own rules refuse
	// it (INV-arbiter-2/3), and no spare line may name it.
	second := reqUnit(thirdCard, "az-2", zeroRAMKey, 3, 1002)
	for i := 0; i < 3; i++ {
		if res := f.a.Acquire(second); res.State == "granted" {
			t.Fatalf("a second zero-RAM job behind the first's live lease was granted")
		}
	}
	if rel := f.a.Release(Request{Owner: "az-1"}); rel.State != "released" {
		t.Fatalf("release az-1 = %q", rel.State)
	}
	// The release of a managed lease arms the flip cool-off's hot-model
	// evidence (release.go). This test is about the zero-RAM spare lines, not
	// the cool-off: let the window lapse so the strictly weaker second ask is
	// weighed on the spare alone (operator ruling 2026-12-06: a strictly
	// weaker warm-adopt waits out the cool-off — cooloff_work_test.go pins it).
	f.clk.advance(f.a.cardFlipCooloff(thirdCard) + time.Second)
	if res := f.a.Acquire(second); res.State != "granted" {
		t.Fatalf("the second zero-RAM job after the first's release = %q (%+v), want granted", res.State, res.Refusal)
	}
	var spared []string
	for _, l := range *lines {
		if strings.Contains(l, " event=host_lock_spared ") {
			spared = append(spared, l)
		}
	}
	if len(spared) != 2 {
		t.Fatalf("two grants beside the exclusion must be two spare lines, got:\n%s", strings.Join(spared, "\n"))
	}
	wantFields(t, spared[0], "owner=peer", "reason=runtime="+zeroRAMKey, "requester=az-1")
	wantFields(t, spared[1], "owner=peer", "requester=az-2")
}
