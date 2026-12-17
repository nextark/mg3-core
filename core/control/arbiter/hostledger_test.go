package arbiter

// hostledger_test.go: the host-RAM ledger (INV-arbiter-13, operator
// 2026-11-14: "why would we block something on RAM that doesn't need RAM").
// The fixture is the two-card host: the an excluded runtime card (fixtureCard: resident
// model-coding, the excluded peer) and the other card (thirdCard: resident
// other.q5), with every runtime declared and the probe faked.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

const gib = int64(1) << 30

var errProbe = errors.New("probe: unreadable")

type ledgerFixture struct {
	a       *Arbiter
	clk     *fakeClock
	loaded  map[string]string
	unitUp  string
	avail   int64
	availOK bool
	anon    map[string]int64 // by unit name; absent = unreadable
	extAnon int64
	extUp   bool
}

// ledgerUnit is each runtime's unit name in the fixture.
func ledgerUnit(key string) string {
	return "mg3-llm-" + strings.ReplaceAll(key, ".", "-") + ".service"
}

// newLedgerArb builds the fixture. host is the cards.json host block fragment
// ("" for none). an excluded runtime declares 34 GiB, the resident 12 GiB, other.q5 17.5 GiB.
func newLedgerArb(t *testing.T, host string) *ledgerFixture {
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
	models := `{"models":{` + strings.Join([]string{
		model("model-coding", 12*gib, ""),
		model(excludedPeerKey, 34*gib, `,"host_ram_exclusion":true`),
		model(holdingPeerKey, 44*gib, `,"host_ram_exclusion":true,"holds_cards":["`+thirdCard+`"]`),
		model(heldResident, 35*gib/2, ""),
	}, ",") + `}}`
	cards := `{` + host + `"cards": [
  {"uuid": "` + fixtureCard + `", "bdf": "00000000:01:00.0",
   "vram_floor_mb": 19000, "resident_lane": "model-coding", "resident_model_key": "model-coding",
   "swappable_model_keys": ["` + excludedPeerKey + `", "` + holdingPeerKey + `"],
   "flip_hold_secs": 60, "heartbeat_timeout_secs": 180,
   "refusal_fresh_secs": 300, "min_ttl_secs": 30, "max_ttl_secs": 7200},
  {"uuid": "` + thirdCard + `", "bdf": "00000000:02:00.0",
   "vram_floor_mb": 1000, "resident_lane": "other.q5", "resident_model_key": "` + heldResident + `",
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

const reserve4 = `"host":{"ram_reserve_bytes":4294967296},`

// render is a Persona-A-shaped external acquire declaring need bytes.
func render(card, owner, job string, prio int, need int64) Request {
	return Request{Card: card, Owner: owner, Priority: prio, TTLSeconds: 900, OwnerPID: 1002,
		JobID: job, Reason: "render", HostRAMBytes: need}
}

// grantProfileS admits the excluded peer on the empty an excluded runtime card with the host
// free, then reports it loaded at its measured anon.
func (f *ledgerFixture) grantProfileS(t *testing.T, prio int, anon int64) Request {
	t.Helper()
	f.avail = 55 * gib
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, prio, 1000)
	res := f.a.Acquire(excluded_runtime)
	if res.State != "granted" {
		t.Fatalf("an excluded runtime on a free host = %q (%+v), want granted", res.State, res.Refusal)
	}
	if res.Grant == nil || res.Grant.HostRAMBytes != 34*gib {
		t.Fatalf("the start record must carry the admitted figure (need + reserved = 34 GiB), got %+v", res.Grant)
	}
	f.loaded[fixtureCard], f.unitUp = excludedPeerKey, excludedPeerKey
	f.anon[ledgerUnit(excludedPeerKey)] = anon
	return excluded_runtime
}

func hostLockWhy(t *testing.T, f *ledgerFixture, req Request, res Result, want string) {
	t.Helper()
	if res.State != refusalKindHostLock {
		t.Fatalf("state = %q, want %q", res.State, refusalKindHostLock)
	}
	got := f.a.extOutcome[req.Card+"|"+req.Owner]
	if req.Unit != "" {
		got = f.a.managedOutcome[req.Card+"|"+req.Owner+"|"+req.JobID]
	}
	if !strings.Contains(got, want) {
		t.Fatalf("journal outcome %q, want it to name %q", got, want)
	}
}

// A FLUX-sized render runs beside a live an excluded runtime lease when it fits; a video's
// does not, and is refused by the fit, named.
func TestADeclaredRenderRunsBesideProfileSWhenItFits(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.grantProfileS(t, 2, 31*gib)
	f.avail = 30 * gib // after an excluded runtime loaded; it may still grow 3 GiB

	video := render(thirdCard, "gpu-persona-a-aaaaaaaaaaaa", "video", 2, 34*gib)
	hostLockWhy(t, f, video, f.a.Acquire(video), "host_ram_fit")
	why := ""
	f.a.logf = func(format string, args ...any) { why += sprintf(format, args...) }
	f.a.extOutcome = nil
	f.a.Acquire(video)
	if !strings.Contains(why, sprintf("host_ram_fit need=%d reserved=%d available=%d", 34*gib, 3*gib, 26*gib)) {
		t.Fatalf("the refusal must name need, reserved and available, got %q", why)
	}

	flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 2, 18*gib)
	if res := f.a.Acquire(flux); res.State != "granted" {
		t.Fatalf("an 18 GiB render beside an excluded runtime with 26 GiB free of reserve = %q (%+v), want granted", res.State, res.Refusal)
	}
}

// An excluded admission beside a live DECLARED render: admitted when it fits,
// refused by the fit when it does not.
func TestProfile_SIsAdmittedBesideADeclaredRenderWhenItFits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		avail int64
		want  string
	}{
		"fits":         {55 * gib, "granted"},
		"does not fit": {40 * gib, refusalKindHostLock},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			f.avail, f.extUp, f.extAnon = 55*gib, true, 2*gib
			flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 2, 18*gib)
			if res := f.a.Acquire(flux); res.State != "granted" {
				t.Fatalf("the render on a free host = %q", res.State)
			}
			f.extAnon = 14 * gib // rendering: 4 GiB more to come
			f.avail = tc.avail
			excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
			res := f.a.Acquire(excluded_runtime)
			if res.State != tc.want {
				t.Fatalf("an excluded runtime beside a declared render = %q (%+v), want %q", res.State, res.Refusal, tc.want)
			}
			if tc.want != "granted" {
				hostLockWhy(t, f, excluded_runtime, res, "host_ram_fit")
			}
		})
	}
}

// Undeclared work keeps INV-arbiter-12's exclusion exactly, both ways.
func TestAnUndeclaredRenderKeepsTheBlanketExclusion(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.avail = 55 * gib
	old := render(thirdCard, "gpu-persona-a-aaaaaaaaaaaa", "old", 2, 0)
	if res := f.a.Acquire(old); res.State != "granted" {
		t.Fatalf("an undeclared render on a free host = %q", res.State)
	}
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
	hostLockWhy(t, f, excluded_runtime, f.a.Acquire(excluded_runtime), "external_lease_live")

	g := newLedgerArb(t, reserve4)
	g.grantProfileS(t, 2, 31*gib)
	g.avail = 55 * gib // plenty: RAM is not why it waits
	undeclared := render(thirdCard, "gpu-persona-a-cccccccccccc", "old", 2, 0)
	hostLockWhy(t, g, undeclared, g.a.Acquire(undeclared), "held_by=excluded_runtime")
}

// A swap credits the runtime it stops: an excluded runtime over the loaded resident fits on
// the resident's usage; the same host refuses it when that runtime stays.
func TestASwapCreditsTheRuntimeItStops(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		card string
		fits bool
	}{
		"the swap stops it":        {fixtureCard, true},
		"it stays on another card": {thirdCard, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			key := "model-coding"
			if tc.card == thirdCard {
				key = heldResident
			}
			f.loaded[tc.card] = key
			f.anon[ledgerUnit(key)] = 10 * gib
			f.avail = 36 * gib // 34 + 4 reserve needs 38: only the stopped runtime's usage makes it
			excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
			res := f.a.Acquire(excluded_runtime)
			got := f.a.managedOutcome[excluded_runtime.Card+"|"+excluded_runtime.Owner+"|"+excluded_runtime.JobID]
			if fit := !strings.Contains(got, "host_ram_fit"); fit != tc.fits {
				t.Fatalf("fit = %v (state %q, journal %q), want %v", fit, res.State, got, tc.fits)
			}
		})
	}
}

func TestAnUnreadableMemAvailableAdmitsNothingTheLedgerWeighs(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.availOK = false
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
	hostLockWhy(t, f, excluded_runtime, f.a.Acquire(excluded_runtime), "host_ram_unknown=mem_available_unreadable")
	f.availOK = true
	f.grantProfileS(t, 2, 31*gib)
	f.availOK = false
	flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 2, gib)
	hostLockWhy(t, f, flux, f.a.Acquire(flux), "host_ram_unknown=mem_available_unreadable")
}

// Declaring is never worse than not declaring (personaA-61, 2026-11-14): where
// the blanket rule admits (no excluded runtime holding, loaded or owed), a
// declared render is granted exactly like an undeclared one, whatever the
// ledger would say; beside an excluded runtime the ledger weighs it.
func TestDeclaringIsNeverWorseThanNotDeclaring(t *testing.T) {
	t.Parallel()
	for name, need := range map[string]int64{"undeclared": 0, "declared far past the fit": 60 * gib} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			f.availOK = false // a weighed request would be host_ram_unknown
			video := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "video", 2, need)
			if res := f.a.Acquire(video); res.State != "granted" {
				t.Fatalf("on a host no exclusion touches = %q (%+v), want granted", res.State, res.Refusal)
			}
		})
	}
	t.Run("declared beside an excluded runtime", func(t *testing.T) {
		t.Parallel()
		f := newLedgerArb(t, reserve4)
		f.grantProfileS(t, 2, 31*gib)
		f.avail = 23 * gib
		video := render(thirdCard, "gpu-persona-a-cccccccccccc", "video", 2, 60*gib)
		hostLockWhy(t, f, video, f.a.Acquire(video), "host_ram_fit")
	})
}

// An unreadable usage reserves the holder's whole declaration.
func TestAnUnreadableUsageCountsTheWholeDeclaration(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.grantProfileS(t, 2, 31*gib)
	f.avail = 30 * gib
	flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 2, 18*gib)
	delete(f.anon, ledgerUnit(excludedPeerKey)) // reserved: 34 GiB, not 3
	hostLockWhy(t, f, flux, f.a.Acquire(flux), "host_ram_fit")
	f.anon[ledgerUnit(excludedPeerKey)] = 31 * gib
	if res := f.a.Acquire(flux); res.State != "granted" {
		t.Fatalf("with the usage readable the render fits, got %q", res.State)
	}
}

// The reserve is the config fact: the same host fits an excluded runtime under a 4 GiB
// reserve and not under 8; with no host block nothing fits. (An excluded
// admission is always weighed by the ledger.)
func TestTheReserveComesFromConfig(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		host string
		want string
	}{
		"4 GiB":   {reserve4, ""},
		"8 GiB":   {`"host":{"ram_reserve_bytes":8589934592},`, "host_ram_fit"},
		"no host": {"", "host_ram_unknown=host_ram_reserve_unconfigured"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, tc.host)
			f.avail = 40 * gib // 34 + 4 = 38 fits; 34 + 8 = 42 does not
			excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 2, 1000)
			res := f.a.Acquire(excluded_runtime)
			if tc.want == "" {
				if res.State != "granted" {
					t.Fatalf("state = %q (%+v), want granted", res.State, res.Refusal)
				}
				return
			}
			hostLockWhy(t, f, excluded_runtime, res, tc.want)
		})
	}
}

// Renewal: a weaker holder yields when a stronger request does not fit and its
// release would make it fit; never to equal work mid-generation, and never
// when its release would not make the fit.
func TestTheLedgerYieldsAWeakerHolderOnlyWhenItsReleaseMakesTheFit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		claimPrio int
		need      int64
		yield     bool
	}{
		"a stronger render that fits once an excluded runtime goes":      {1, 34 * gib, true},
		"an equal render while an excluded runtime generates":            {3, 34 * gib, false},
		"a stronger render too big even without an excluded runtime":     {1, 60 * gib, false},
		"a stronger render that already fits beside an excluded runtime": {1, 18 * gib, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			excluded_runtime := f.grantProfileS(t, 3, 31*gib)
			f.avail = 30 * gib
			video := render(thirdCard, "gpu-persona-a-aaaaaaaaaaaa", "video", tc.claimPrio, tc.need)
			f.a.Acquire(video) // refused or granted; a refusal leaves its claim
			r := f.a.Renew(excluded_runtime)
			if r.Yielded != tc.yield || (tc.yield && r.YieldReason != "host_ram_priority") {
				t.Fatalf("an excluded runtime's renewal yield=%v reason=%q, want yield=%v host_ram_priority", r.Yielded, r.YieldReason, tc.yield)
			}
		})
	}
}

// And the other way: a declared render yields at its boundary to a stronger
// an excluded runtime claim its release makes fit.
func TestADeclaredRenderYieldsToProfile_SItsReleaseMakesFit(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	f.avail, f.extUp, f.extAnon = 55*gib, true, 2*gib
	flux := render(thirdCard, "gpu-persona-a-bbbbbbbbbbbb", "flux", 3, 18*gib)
	if res := f.a.Acquire(flux); res.State != "granted" {
		t.Fatalf("the render = %q", res.State)
	}
	f.extAnon, f.avail = 18*gib, 37*gib // an excluded runtime needs 34 + 4: only the render's 18 GiB makes it
	excluded_runtime := reqUnit(fixtureCard, "excluded_runtime", excludedPeerKey, 1, 1000)
	hostLockWhy(t, f, excluded_runtime, f.a.Acquire(excluded_runtime), "host_ram_fit")
	r := f.a.Renew(flux)
	if !r.Yielded || r.YieldReason != "host_ram_priority" {
		t.Fatalf("the render's renewal yield=%v reason=%q, want host_ram_priority", r.Yielded, r.YieldReason)
	}
}

// A claim that holds other cards is weighed with their loaded runtimes
// credited, before its emptying ships (2026-11-16 11:58:25/15:51:22,
// excluded_runtime-deepseek): where only that credit makes the fit, the held card's stop
// ships; where it does not, the fit line names what it credited.
func TestAHeldCardsClaimIsWeighedWithTheRuntimesItStops(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		avail int64
		want  string
	}{
		"the credit makes the fit": {40 * gib, "held_card_loaded=" + thirdCard + ":" + heldResident},
		"it does not": {30 * gib, sprintf("host_ram_fit need=%d reserved=0 available=%d credited=%s:%d",
			44*gib, 36*gib, heldResident, 10*gib)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLedgerArb(t, reserve4)
			f.loaded[thirdCard] = heldResident
			f.anon[ledgerUnit(heldResident)] = 10 * gib
			f.avail = tc.avail // 44 + 4 reserve needs 48
			why := ""
			f.a.logf = func(format string, args ...any) { why += sprintf(format, args...) }
			f.a.Acquire(reqUnit(fixtureCard, "deep", holdingPeerKey, 1, 1000))
			if !strings.Contains(why, "why="+tc.want+" ") {
				t.Fatalf("journal %q, want why=%s", why, tc.want)
			}
		})
	}
}
