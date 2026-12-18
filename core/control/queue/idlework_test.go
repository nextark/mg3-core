package queue

import (
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Idle with work (INV-queue-27, / §7 Packet E): an entry
// free while eligible work in no correctness hold waits for it is measured,
// the best waiting job and its hold are named, and an accept ends the spell.

const idleEntry = "card-GPU-11111111-2222-3333-4444-555555555555"

// idleSeam is an EntryAdmit + EntryHold fake: an entry is busy once it
// accepts, `refuse` answers busy at the offer while reading free (a wedged
// actor), `holdAt` holds the entry for that priority and weaker.
type idleSeam struct {
	mu     sync.Mutex
	busy   map[string]bool
	refuse bool
	holdAt map[string]int
}

func newIdleSeam() *idleSeam { return &idleSeam{busy: map[string]bool{}, holdAt: map[string]int{}} }

func (s *idleSeam) EntryFree(entry string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.busy[entry]
}

func (s *idleSeam) EntryHeld(entry string, priority int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.holdAt[entry]
	return ok && priority >= p
}

func (s *idleSeam) OfferEntry(entry string, _ wire.Dispatched) OfferOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse || s.busy[entry] {
		return OfferBusy
	}
	s.busy[entry] = true
	return OfferAccepted
}

func (s *idleSeam) Offer(wire.Dispatched) OfferOutcome { return OfferBusy }
func (s *idleSeam) Cancel(string) error                { return nil }

func newIdleHarness(t *testing.T) (*Queue, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_795_600_000, 0))
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "idlework"), Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	return q, clk
}

func dispatchIdle(t *testing.T, q *Queue, s *idleSeam) OfferOutcome {
	t.Helper()
	_, out, err := q.Dispatch(s)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return out
}

func TestIdleWithWorkCountsAFreeEntryWithEligibleWork(t *testing.T) {
	t.Parallel()
	q, clk := newIdleHarness(t)
	seam := newIdleSeam()
	seam.refuse = true // the entry reads free and answers busy: the wedge class
	t0 := clk.Now()
	j := admitLabeled(t, q, "svc", "model-coding", "", 3)

	dispatchIdle(t, q, seam)
	spells := q.IdleWithWork()
	if len(spells) != 1 || spells[0].Entry != idleEntry || spells[0].JobID != j || spells[0].Priority != 3 ||
		spells[0].Since != float64(t0.Unix()) {
		t.Fatalf("spells after the first pass = %+v, want one on %s naming %s since t0", spells, idleEntry, j)
	}

	clk.Advance(130 * time.Second)
	dispatchIdle(t, q, seam)
	if spells := q.IdleWithWork(); len(spells) != 1 || spells[0].Since != float64(t0.Unix()) {
		t.Fatalf("a spell keeps its start while it holds: %+v", spells)
	}

	// The entry takes the job: the accept makes it busy and ends the spell.
	seam.refuse = false
	clk.Advance(5 * time.Minute) // past the refusal cooldown
	if out := dispatchIdle(t, q, seam); out != OfferAccepted {
		t.Fatalf("dispatch = %v, want accepted", out)
	}
	if spells := q.IdleWithWork(); len(spells) != 0 {
		t.Fatalf("an accept ends the spell, got %+v", spells)
	}
	m, err := q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	for _, e := range m.Entries {
		if e.Entry == idleEntry {
			if want := 130.0 + 300; e.IdleWithWorkSecs24h != want || e.IdleWithWorkNow != nil {
				t.Fatalf("entry metrics = %+v, want %v s idle with work in 24 h and no standing spell", e, want)
			}
			return
		}
	}
	t.Fatalf("metrics name no %s: %+v", idleEntry, m.Entries)
}

func TestIdleWithWorkIgnoresAHeldEntry(t *testing.T) {
	t.Parallel()
	q, _ := newIdleHarness(t)
	seam := newIdleSeam()
	seam.holdAt[idleEntry] = 3 // the arbiter named a holder for P3 and weaker
	admitLabeled(t, q, "svc", "model-coding", "", 3)
	dispatchIdle(t, q, seam)
	if spells := q.IdleWithWork(); len(spells) != 0 {
		t.Fatalf("a held entry is not free: spells = %+v", spells)
	}

	// A job in a correctness hold is not eligible work: a named model no
	// profile reports (named_model_not_loaded) on a free entry.
	q2, _ := newIdleHarness(t)
	r := q2.Admit(AdmitInput{Subject: "svc", Persona: "model-chat", NamedModel: "remote-model-x"})
	if r.Error != nil {
		t.Fatalf("admit: %v", r.Error)
	}
	dispatchIdle(t, q2, newIdleSeam())
	if spells := q2.IdleWithWork(); len(spells) != 0 {
		t.Fatalf("a job in a correctness hold is not eligible work: spells = %+v", spells)
	}

	// A strictly stronger job is not held by the P3 answer: its spell names it.
	q3, _ := newIdleHarness(t)
	held := newIdleSeam()
	held.holdAt[idleEntry] = 3
	held.refuse = true
	admitLabeled(t, q3, "svc", "model-coding", "", 3)
	p2 := admitLabeled(t, q3, "svc", "model-coding", "", 2)
	dispatchIdle(t, q3, held)
	if spells := q3.IdleWithWork(); len(spells) != 1 || spells[0].JobID != p2 {
		t.Fatalf("spells = %+v, want the P2 job the P3 hold does not hold", spells)
	}
}

func TestIdleWithWorkNamesTheHold(t *testing.T) {
	t.Parallel()
	// (A drained job is no spell at all: TestIdleWithWorkIgnoresTheDeployDrain.)
	// A free entry whose best job no hold names is a scheduler defect: none.
	q2, _ := newIdleHarness(t)
	wedged := newIdleSeam()
	wedged.refuse = true
	admitLabeled(t, q2, "svc", "model-coding", "", 3)
	dispatchIdle(t, q2, wedged) // the job was this pass's pick: no hold named
	if spells := q2.IdleWithWork(); len(spells) != 1 || spells[0].Hold != IdleHoldNone {
		t.Fatalf("spells = %+v, want hold %q", spells, IdleHoldNone)
	}
	dispatchIdle(t, q2, wedged) // the busy answer armed the per-job cooldown
	if spells := q2.IdleWithWork(); len(spells) != 1 || spells[0].Hold != CooldownHeld {
		t.Fatalf("spells = %+v, want hold %q", spells, CooldownHeld)
	}
}

// TestIdleWithWorkAlarmLineOncePerMinute: the alarm line is due once the spell
// reaches the alarm, then once a minute while it lasts; a new spell starts
// its own clock.
func TestIdleWithWorkAlarmLineOncePerMinute(t *testing.T) {
	t.Parallel()
	tr := newIdleTracker()
	c := map[string]IdleSpell{"e": {Entry: "e", JobID: "j", Priority: 3, Hold: IdleHoldNone}}
	const alarm = 120.0
	for _, step := range []struct {
		at   float64
		cand map[string]IdleSpell
		due  int
	}{
		{0, c, 0}, {119, c, 0}, {120, c, 1}, {150, c, 0}, {179, c, 0}, {180, c, 1},
		{181, nil, 0}, {182, c, 0}, {301, c, 0}, {302, c, 1},
	} {
		if got := tr.observe(step.cand, nil, step.at, alarm); len(got) != step.due {
			t.Fatalf("at %v s: due lines = %+v, want %d", step.at, got, step.due)
		}
	}
	if got := tr.secs24h(302)["e"]; got != 181+120 {
		t.Fatalf("idle seconds = %v, want %v (an ended spell of 181 s and a standing one of 120 s)", got, 181+120)
	}
}

// TestIdleWithWorkIgnoresTheDeployDrain: a job the deploy drain holds waits on
// purpose (INV-queue-24); a free entry with only drained work queued is not
// idle with work (operator 2026-11-25: the drain read as a false positive).
func TestIdleWithWorkIgnoresTheDeployDrain(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	admitQueued(t, q, "s-p3", "model-coding", 3)
	if _, err := q.Drain(clk.Now().Add(10*time.Minute), "test deploy"); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	seam := newIdleSeam()
	for i := 0; i < 3; i++ {
		_, _, _ = q.Dispatch(seam)
		clk.Advance(time.Minute)
	}
	if spells := q.IdleWithWork(); len(spells) != 0 {
		t.Fatalf("a drained queue counted as idle with work: %+v", spells)
	}
}

// TestIdleWithWorkPausesDuringAFlip: an entry free with work waiting that
// enters a flip (its reported loaded profile changes) before the alarm does
// NOT accumulate idle-with-work for the flip's duration, and resumes once the
// entry is free with no flip in flight (the runtime rotation's false
// positives). The flip state is the queue's own loaded-runtime observation
// (the ProfileReadiness seam observeRank feeds through
// `q.order.switches.observe`); the test drives it through a fake readiness.
func TestIdleWithWorkPausesDuringAFlip(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_795_600_000, 0))
	profiles := &flipProfiles{loaded: map[string]string{idleEntry: "rt.a"}}
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "idleflip"), Options{Clock: clk, Profiles: profiles})
	t.Cleanup(func() { _ = q.Close() })
	seam := newIdleSeam()
	seam.refuse = true // the entry reads free and answers busy: the wedge class
	admitLabeled(t, q, "svc", "model-coding", "", 3)

	// The first pass observes the entry's runtime: the flip is in flight
	// (first observation), so no spell counts yet.
	dispatchIdle(t, q, seam)
	// A second pass on the SAME runtime: settled — the spell counts.
	clk.Advance(30 * time.Second)
	dispatchIdle(t, q, seam)
	if spells := q.IdleWithWork(); len(spells) != 1 {
		t.Fatalf("spells after the settled pass = %+v, want one standing", spells)
	}

	// The flip: the entry reports a DIFFERENT runtime. The spell pauses —
	// its accumulated total stops growing. (The flip is observed at the next
	// dispatch pass: observeRank reads the profile once per pass, so the
	// pass that changes the profile is the pass that observes the change.)
	profiles.mu.Lock()
	profiles.loaded[idleEntry] = "rt.b"
	profiles.mu.Unlock()
	clk.Advance(100 * time.Second)
	dispatchIdle(t, q, seam) // observes rt.b: the spell pauses at this pass
	// Read the total AT the pausing pass: the settled pass's 30 s is the
	// whole count; the flip's span has not been folded in.
	m, err := q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	for _, e := range m.Entries {
		if e.Entry == idleEntry && e.IdleWithWorkSecs24h > 30 {
			t.Fatalf("the pause counted: %v s idle with work, want <= 30 (the flip's time never counts)", e.IdleWithWorkSecs24h)
		}
	}

	// The flip lands: the entry reports rt.b stable (already folded at the
	// previous pass). The spell resumes — its accumulated total grows again
	// from the settled point.
	clk.Advance(60 * time.Second)
	dispatchIdle(t, q, seam)
	m, err = q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	for _, e := range m.Entries {
		if e.Entry == idleEntry {
			if e.IdleWithWorkSecs24h <= 30 {
				t.Fatalf("the resumed spell did not count: %v s idle with work, want > 30 (the settled pass's span plus the resumed one)", e.IdleWithWorkSecs24h)
			}
			return
		}
	}
	t.Fatalf("metrics name no %s: %+v", idleEntry, m.Entries)
}

// TestIdleDueCarriesTheAccumulatedSecondsNotTheWallClockSpan is the alarm
// line's own figure pin: the alarm line a crossed spell reports is the
// ACCUMULATED flip-excluded total, never the wall-clock span since the spell's
// start. The spell accumulates 120 s (the alarm) and crosses it at 120; it
// pauses over a flip (the paused span never counts, the accumulated total
// stands at 120); it resumes and crosses the alarm again at 240 on the
// per-minute cadence. The second line's figure is the accumulated 160 s
// (120 + the resumed 40), NOT the 240 s wall-clock span since the spell's
// start — the alarm lines stop counting flip time as idle. RED on the pre-fix
// code: the wall-clock figure (now - Since) reads 240, so a pin on the
// accumulated figure fails.
func TestIdleDueCarriesTheAccumulatedSecondsNotTheWallClockSpan(t *testing.T) {
	t.Parallel()
	tr := newIdleTracker()
	const alarm = 120.0
	c := map[string]IdleSpell{"e": {Entry: "e", JobID: "j", Priority: 3, Hold: IdleHoldNone}}
	// The spell is first seen at 0 (its anchor): no accumulation yet.
	if due := tr.observe(c, nil, 0, alarm); len(due) != 0 {
		t.Fatalf("due lines at 0 s = %+v, want 0 (the spell just started)", due)
	}
	// The spell accumulates 120 s (the alarm) with no flip and crosses it.
	due := tr.observe(c, nil, 120, alarm)
	if len(due) != 1 {
		t.Fatalf("due lines at 120 s = %+v, want 1 (the spell crossed the alarm)", due)
	}
	if got := due[0].secs; got != 120 {
		t.Fatalf("first alarm figure = %v, want 120 (the accumulated total)", got)
	}
	// The flip: the entry pauses. A paused spell never accumulates and never
	// alarms (the accumulated total stands at 120).
	pausedFlip := map[string]bool{"e": true}
	if due := tr.observe(c, pausedFlip, 200, alarm); len(due) != 0 {
		t.Fatalf("due lines during the pause = %+v, want 0 (a paused spell never alarms)", due)
	}
	// The flip lands: the spell resumes. At 240 the accumulated total is
	// 120 + (240 - 200) = 160 (the resumed span folds from the last counting
	// pass, 200). The alarm crossed again on the per-minute cadence (logged at
	// 120, +idleLogEvery 60 <= 240). The wall-clock span since the spell's
	// start would be 240 s; the line must report the accumulated figure (the
	// paused 80 s never counts).
	due = tr.observe(c, nil, 240, alarm)
	if len(due) != 1 {
		t.Fatalf("due lines after the resume = %+v, want 1 (the resumed spell crossed the alarm)", due)
	}
	if got := due[0].secs; got != 160 {
		t.Fatalf("alarm figure = %v, want 160 (the accumulated flip-excluded total, NOT the %v s wall-clock span — the paused span never counts)", got, 240)
	}
}

// flipProfiles is the flip test's fake ProfileReadiness seam: the test drives
// which runtime each entry reports loaded (the queue's flip state).
type flipProfiles struct {
	mu     sync.Mutex
	loaded map[string]string
}

func (f *flipProfiles) LoadedProfile(Job) string { return "" }
func (f *flipProfiles) EntryProfile(entry string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loaded[entry]
}

// freeSeam reads every entry free and accepts every offer.
type freeSeam struct{ offers []string }

func (s *freeSeam) EntryFree(string) bool { return true }
func (s *freeSeam) OfferEntry(_ string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, d.JobID)
	return OfferAccepted
}
func (s *freeSeam) Offer(wire.Dispatched) OfferOutcome { return OfferBusy }
func (s *freeSeam) Cancel(string) error                { return nil }

// A job below band 1 that the fallback gate keeps off a free entry (band-1
// work is queued for it, here held for a model that is not loaded yet) waits
// in a named hold. Until 2026-12-02 the gate had no name: the rows read
// showed the job as next in order and the idle spell read `none`, which the
// alarm calls a scheduler defect.
func TestTheFallbackGateIsANamedHold(t *testing.T) {
	t.Parallel()
	q := demandTestHarness(t, &fakeDemandProfiles{loaded: "alpha-profile"}, nil)
	admitNamedOn(t, q, "s:p1", "rbq.device-b", "model-small", 1) // held for its profile: demand on the slot
	waiting := admitNamedOn(t, q, "s:p3", "rbq.device-b", "", 3)
	seam := &freeSeam{}
	if _, _, err := q.Dispatch(seam); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(seam.offers) != 0 {
		t.Fatalf("offers = %v, want none: the slot is kept for the band-1 job", seam.offers)
	}
	if got := q.WaitHolds()[waiting]; got.Reason != string(P1DemandDeferred) {
		t.Fatalf("the waiting job's hold = %+v, want %q", got, P1DemandDeferred)
	}
	spells := q.IdleWithWork()
	if len(spells) != 1 || spells[0].Entry != remoteRb || spells[0].JobID != waiting || spells[0].Hold != string(P1DemandDeferred) {
		t.Fatalf("spells = %+v, want the slot idle for the waiting job under %q", spells, P1DemandDeferred)
	}
}
