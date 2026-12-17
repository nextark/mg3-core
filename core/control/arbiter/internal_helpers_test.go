package arbiter

// Internal shared test substrate for the arbiter invariant suite (INV-arbiter-1..12).
// Every test builds an Arbiter over the regdir fixture registry with injected
// fakes for liveness, VRAM and host-RAM exclusion, plus a controllable clock via
// the unexported clockOver seam, so no hot path sleeps on wall time. No test
// reads the kernel tree or any previous session state; each is hermetic to its own
// (temp in-memory or file) store.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// fixtureCard is the single governed card the regdir fixture publishes.
const fixtureCard = "GPU-11111111-2222-3333-4444-555555555555"

// secondCard is a second governed card so INV-arbiter-10 (card-local demand) can
// assert demand does not cross the physical boundary.
const secondCard = "GPU-BBBBBBBB-0000-0000-0000-000000000002"

// thirdCard is a second REGISTRY card (regdir/cards.json) whose bounds carry no
// refusal_fresh_secs: the waiting-claim freshness window is unconfigured there,
// so a live waiting claim's cooloff cannot be bounded (INV-arbiter-11's
// "expire under the refusal-freshness window" has no window). It exists so the
// claimable report's unbounded state is reachable through real refusals.
const thirdCard = "GPU-22222222-3333-4444-5555-666666666666"

// errLivenessGone is the error a fake liveness source returns when a PID is not a
// live process (its start-ticks cannot be read).
var errLivenessGone = errors.New("liveness: pid gone")

// fakeClock is a controllable clock. It is not the production clock; the arbiter
// is clock-owned for its flip-hold, TTL and refusal-freshness windows, so all
// timing in these tests runs on it and no hot path sleeps on wall time.
type fakeClock struct{ t time.Time }

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_730_000_000, 0)} }

func (c *fakeClock) now() time.Time { return c.t }

// advance moves the clock forward by d.
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// fakeLiveness reports a PID's start-ticks from `start`; a PID in `gone` (or
// absent) reports errLivenessGone.
type fakeLiveness struct {
	start map[int]int64
	gone  map[int]bool
}

func newFakeLiveness() *fakeLiveness {
	return &fakeLiveness{
		start: map[int]int64{1000: 999, 1001: 888, 1002: 777},
		gone:  map[int]bool{},
	}
}

func (f *fakeLiveness) StartTicks(pid int) (int64, error) {
	if f.gone[pid] {
		return 0, errLivenessGone
	}
	if v, ok := f.start[pid]; ok {
		return v, nil
	}
	return 0, errLivenessGone
}

func (f *fakeLiveness) markGone(pid int) { f.gone[pid] = true }

// fakeVram reports per-card free VRAM; `unreadable` makes FreeMB return an error.
type fakeVram struct {
	free       map[string]int
	unreadable bool
}

func newFakeVram() *fakeVram {
	return &fakeVram{free: map[string]int{fixtureCard: 50000, secondCard: 40000}}
}

func (v *fakeVram) FreeMB(card string, _ time.Time) (int, error) {
	if v.unreadable {
		return 0, errVRAMUnproven
	}
	return v.free[card], nil
}

// fakeHostram reports which roles are in the host-RAM exclusion class.
type fakeHostram struct {
	excl map[string]bool
}

func newFakeHostram() *fakeHostram {
	return &fakeHostram{excl: map[string]bool{}}
}

// excluded marks a role as in the host-RAM exclusion class (INV-arbiter-12).
func (h *fakeHostram) excluded(role string) { h.excl[role] = true }

func (h *fakeHostram) Excluded(role string) bool { return h.excl[role] }

// newArb builds an Arbiter over the regdir fixture with all fakes injected and a
// controllable clock. When file is true, the store is file-backed in a temp
// directory so restart/persistence behavior (INV-arbiter-11) can be observed.
func newArb(t *testing.T, file bool) (*Arbiter, *fakeClock, *fakeLiveness, *fakeVram, *fakeHostram) {
	t.Helper()
	reg, err := config.Load("regdir")
	if err != nil {
		t.Fatalf("load regdir: %v", err)
	}
	liv := newFakeLiveness()
	vr := newFakeVram()
	hs := newFakeHostram()
	var path string
	if file {
		path = t.TempDir()
	}
	a, err := NewWithDeps(reg, []string{fixtureCard, secondCard}, nil, liv, vr, hs, path)
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	clk := newClock()
	a.clockOver = clk.now
	return a, clk, liv, vr, hs
}

// req builds a Request on the fixture card. It names the fixture resident unit
// (Unit — the host-RAM classification input and the row's recorded unit).
func req(owner string, prio, pid int) Request {
	return Request{
		Card:       fixtureCard,
		Owner:      owner,
		Unit:       "model-coding",
		Priority:   prio,
		TTLSeconds: 900,
		OwnerPID:   pid,
		JobID:      "job-" + owner,
		Reason:     "interactive",
	}
}

// reqOn builds a Request on the second card.
func reqOn(card string, owner string, prio, pid int) Request {
	return Request{
		Card:       card,
		Owner:      owner,
		Unit:       "model-coding",
		Priority:   prio,
		TTLSeconds: 900,
		OwnerPID:   pid,
		JobID:      "job-" + owner,
		Reason:     "interactive",
	}
}

// reopenArb rebuilds an Arbiter over the same file-backed store as a previous
// arbiter, simulating an arbiter restart. It returns the new arbiter and a clock
// pinned at the caller-supplied instant so restart-persistence (INV-arbiter-11)
// can be observed across the boundary.
func reopenArb(t *testing.T, live *fakeLiveness, vr *fakeVram, hs *fakeHostram, path string) (*Arbiter, *fakeClock) {
	t.Helper()
	reg, err := config.Load("regdir")
	if err != nil {
		t.Fatalf("load regdir: %v", err)
	}
	a, err := NewWithDeps(reg, []string{fixtureCard, secondCard}, nil, live, vr, hs, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	clk := newClock()
	a.clockOver = clk.now
	return a, clk
}

// r2BandWaits is the band wait table of docs/QUEUE_PLAN.md R2 (the defaults).
var r2BandWaits = [5]int{300, 900, 1800, 3600, 7200}

// uniformWaits is a band wait table with one window for every band.
func uniformWaits(secs int) [5]int { return [5]int{secs, secs, secs, secs, secs} }

// newArbWithBandWaits is newArb over a copy of the regdir fixture whose
// cards.json declares the queue's band wait windows W(1)..W(5)
// (`queue.band_wait_secs`, docs/QUEUE_PLAN.md R2), which the shipped fixture
// leaves at the defaults.
func newArbWithBandWaits(t *testing.T, w [5]int) (*Arbiter, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	entries, err := os.ReadDir("regdir")
	if err != nil {
		t.Fatalf("read regdir: %v", err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join("regdir", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == "cards.json" {
			var doc map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			doc["queue"] = map[string]any{"band_wait_secs": map[string]int{
				"1": w[0], "2": w[1], "3": w[2], "4": w[3], "5": w[4]}}
			if data, err = json.Marshal(doc); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load fixture with band wait windows: %v", err)
	}
	a, err := NewWithDeps(reg, []string{fixtureCard, secondCard}, nil, newFakeLiveness(), newFakeVram(), newFakeHostram(), "")
	if err != nil {
		t.Fatalf("NewWithDeps: %v", err)
	}
	clk := newClock()
	a.clockOver = clk.now
	return a, clk
}
