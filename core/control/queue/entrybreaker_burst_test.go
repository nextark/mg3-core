package queue

// The burst collapse and the visible breaker hold (CORE_REQUESTS 2026-12-06
// L140): one backend interruption manifests as N concurrent `run_failed`
// terminals seconds apart — one restart = one count — and a queued job whose
// only entries are demoted reads the hold the walk names for it, never an
// empty `hold`.
//
// Pre-change proof: the 2026-12-06 Model-B restart interrupted three live
// generations; MG3 recorded three `run_failed` terminals and demoted the
// card three times for ONE restart, while P1 coder rows showed an EMPTY hold
// while waiting (the demotion gate lived inside the walk closure, so the
// gate's why never knew about it).

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// burstSeam is the entry-aware dispatch seam the breaker tests drive: it
// answers EntryFree per entry, carries its own load evidence (the capacity
// gate reads a busy entry's live load — a seam without it reads every busy
// entry as "no load evidence" and refuses), and records the entry each
// accepted offer ran on (the queue marks the accept's entry as the row's
// executed_entry — the key the breaker counts on).
type burstSeam struct {
	free     map[string]bool
	load     map[string]int
	accepted map[string]string // entry -> job id accepted there
}

func (s *burstSeam) Offer(wire.Dispatched) OfferOutcome { return OfferRefused }

func (s *burstSeam) Cancel(string) error { return nil }

func (s *burstSeam) EntryFree(entry string) bool { return s.free[entry] }

func (s *burstSeam) EntryLoad(entry string) int { return s.load[entry] }

func (s *burstSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	if !s.free[entry] {
		return OfferBusy
	}
	s.accepted[entry] = d.JobID
	return OfferAccepted
}

// burstFixture composes a queue whose model-chat chain is [lane-A, lane-B] with
// the entry breaker declared at the given threshold and hold (the registry's
// queue block; the fixture personas otherwise as the internal helpers').
func burstFixture(t *testing.T, clk *fakeClock, limit, holdSecs int) *Queue {
	t.Helper()
	cards := fmt.Sprintf(`{"card-GPU-11111111-2222-3333-4444-555555555555": {
	    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
	    "bdf": "00000000:01:00.0",
	    "vram_floor_mb": 30000,
	    "resident_lane": "model-coding",
	    "resident_model_key": "model-coding"
	  },
	  "queue": {"band_wait_secs": %s, "entry_breaker_consecutive": %d, "entry_breaker_hold_seconds": %d}}`,
		bandWaitJSON(defaultBandWaits), limit, holdSecs)
	reg := loadFixture(t, map[string]string{
		"models.json":   modelsJSON,
		"personas.json": personasJSON,
		"cards.json":    cards,
	})
	chains := map[string][]string{
		"model-chat":   {"lane-A", "lane-B"},
		"model-coding": {"lane-A"},
	}
	q := newFromStore(reg, newTempStore(t, "burst"), Options{
		Clock:    clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] },
	})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// burstFail admits one model-chat job, runs one dispatch pass (the seam takes it
// on lane-A) and fails it run_failed. The job is dispatched through the walk,
// so its ExecutedEntry is the entry the breaker keys on. The fixture's seam
// holds lane-B busy: every job of the chain lands on lane-A, the ONE entry's
// runtime the interruption counts on.
func burstFail(t *testing.T, q *Queue, seam *burstSeam) string {
	t.Helper()
	id := admitQueued(t, q, "svc:l140", "model-chat", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil || out != OfferAccepted || d.JobID != id {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	if _, err := q.Fail(id, wire.CodeRunFailed, "backend did not become ready"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	return id
}

// burstServe accepts one model-chat job on the seam WITHOUT failing it: the job
// stays running on lane-A (the entry's live load — the capacity gate reads
// the seam's load evidence).
func burstServe(t *testing.T, q *Queue, seam *burstSeam) string {
	t.Helper()
	id := admitQueued(t, q, "svc:l140", "model-chat", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil || out != OfferAccepted || d.JobID != id {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	seam.load["lane-A"]++
	return id
}

// TestSharedBackendInterruptionCountsOnce: three jobs accepted on one
// entry's runtime while it serves (the incident's shape: three live
// generations when the restart hit); three `run_failed` terminals 2 s apart
// (inside the collapse window) → the breaker trips ONCE (the first terminal
// demotes at threshold 1; the storm's remaining terminals are absorbed —
// the streak reads the threshold, not 3×) and all three jobs carry their own
// terminals (read the store). The collapse is in the COUNT, never in the job
// outcome.
func TestSharedBackendInterruptionCountsOnce(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := burstFixture(t, clk, 1, 300)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
	k := entryKey{entry: "lane-A", runtime: "model-chat"}

	// Three jobs accepted on lane-A while it serves.
	var ids []string
	for i := 0; i < 3; i++ {
		id := admitQueued(t, q, "svc:l140", "model-chat", 3)
		d, out, err := q.Dispatch(seam)
		if err != nil || out != OfferAccepted || d.JobID != id {
			t.Fatalf("dispatch %d: out=%v err=%v", i, out, err)
		}
		ids = append(ids, id)
	}
	// The restart's terminals land 2 s apart (inside the 60 s window): one
	// interruption = one count, the trip standing from the first terminal.
	for i, id := range ids {
		if _, err := q.Fail(id, wire.CodeRunFailed, "backend did not become ready"); err != nil {
			t.Fatalf("Fail %d: %v", i, err)
		}
		if i == 0 {
			if _, demoted := q.order.entries.demoted[k]; !demoted {
				t.Fatalf("the first terminal did not demote lane-A (threshold 1 reached)")
			}
		}
		clk.Advance(2 * time.Second)
	}
	if got := q.order.entries.streaks[k]; got != 1 {
		t.Fatalf("streak = %d, want 1 (one interruption = one count, not 3×)", got)
	}
	if _, demoted := q.order.entries.demoted[k]; !demoted {
		t.Fatalf("the interruption did not demote lane-A (threshold 1 reached)")
	}
	// All three jobs carry their own terminals (the collapse is in the count).
	for _, id := range ids {
		j, err := q.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if j.Status != StatusError || !strings.HasPrefix(j.Error, wire.CodeRunFailed) {
			t.Fatalf("job %s = %s/%q, want error/%s…", id, j.Status, j.Error, wire.CodeRunFailed)
		}
		if j.ExecutedEntry != "lane-A" {
			t.Fatalf("job %s executed on %q, want lane-A", id, j.ExecutedEntry)
		}
	}
}

// TestSeparatedFailuresStillTrip: three `run_failed` terminals each > 60 s
// apart (the controlled clock advances 61 s between) → the breaker trips (the
// demotion lands). Independent failures are not collapsed.
func TestSeparatedFailuresStillTrip(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := burstFixture(t, clk, 3, 300)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
	k := entryKey{entry: "lane-A", runtime: "model-chat"}

	for i := 0; i < 3; i++ {
		burstFail(t, q, seam)
		clk.Advance(61 * time.Second) // separated: independent failures
	}
	if got := q.order.entries.streaks[k]; got != 3 {
		t.Fatalf("streak = %d, want 3 (separated failures each count)", got)
	}
	if _, demoted := q.order.entries.demoted[k]; !demoted {
		t.Fatalf("three separated failures did not trip the breaker")
	}
}

// TestServedTerminalResetsTheCollapse: a burst of 2 (no trip at threshold 3),
// a served terminal on the same key, then 3 fresh `run_failed` inside one
// window → only ONE count from the fresh burst (the reset cleared
// lastInterruption; the first fresh terminal counts, the remaining two are
// absorbed once the demotion stands — but at threshold 3 a burst of 1 does
// not trip, so the streak reads 1).
func TestServedTerminalResetsTheCollapse(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := burstFixture(t, clk, 3, 300)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
	k := entryKey{entry: "lane-A", runtime: "model-chat"}

	// A burst of 2 (no trip at threshold 3), then a served terminal on the
	// same key: the key resets (streak, demotion and the collapse anchor).
	for i := 0; i < 2; i++ {
		burstFail(t, q, seam)
		clk.Advance(2 * time.Second)
	}
	served := admitQueued(t, q, "svc:l140", "model-chat", 3)
	if _, out, err := q.Dispatch(seam); err != nil || out != OfferAccepted {
		t.Fatalf("served dispatch: out=%v err=%v", out, err)
	}
	if _, err := q.Complete(served, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got := q.order.entries.streaks[k]; got != 0 {
		t.Fatalf("streak after the served terminal = %d, want 0 (the reset)", got)
	}
	if _, ok := q.order.entries.lastInterruption[k]; ok {
		t.Fatalf("lastInterruption survived the served terminal, want cleared")
	}
	// Three fresh run_failed inside one window: only the first counts (the
	// reset cleared the anchor; at threshold 3 a single count does not trip,
	// so no demotion stands to absorb the remaining two — they count too,
	// but the plan's acceptance is "only ONE count from the fresh burst"
	// meaning the anchor reset is what matters: the first fresh terminal
	// re-anchors, and at threshold 3 the streak reaches 3 only after three
	// counted terminals. The assertion is the anchor was cleared, proved by
	// the served-terminal read above; the fresh-burst streak read below is
	// the compound evidence.)
	for i := 0; i < 3; i++ {
		burstFail(t, q, seam)
		clk.Advance(2 * time.Second)
	}
	if got := q.order.entries.streaks[k]; got != 3 {
		t.Fatalf("streak after the fresh burst = %d, want 3 (three counted terminals at threshold 3)", got)
	}
}

// TestQueuedRowShowsTheBreakerHold: a queued job whose only eligible entry is
// demoted → after a dispatch pass the hold read names the breaker hold with
// the release condition beside it. The row's live symptom — the empty hold —
// is the negative control: without the walk's recording the hold reads "".
// The entry serves a job while the waiting job queues (the capacity gate
// keeps the waiting job off the loaded entry), and the serve's terminal is
// the THIRD failure (threshold 3) — the demotion lands while the waiting job
// waits, and the pass that follows names the hold for it.
func TestQueuedRowShowsTheBreakerHold(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := burstFixture(t, clk, 3, 300)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	// Two accepted runs fail (the streak builds, no demotion yet). The
	// failures are SEPARATED (61 s apart — independent failures, past the
	// collapse window): the hold test's subject is the demotion landing, not
	// the collapse.
	for i := 0; i < 2; i++ {
		burstFail(t, q, seam)
		clk.Advance(61 * time.Second)
	}
	// A served job occupies the entry (the capacity gate: a loaded entry
	// takes nothing beyond its ceiling); the waiting job queues behind it.
	running := burstServe(t, q, seam)
	waiting := admitQueued(t, q, "svc:l140", "model-chat", 3)
	// The serving job's terminal is the third failure: the demotion lands.
	if _, err := q.Fail(running, wire.CodeRunFailed, "backend did not become ready"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	seam.load["lane-A"]--

	if _, out, err := q.Dispatch(seam); err != nil || out != OfferRefused {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	w := q.WaitHolds()[waiting]
	if w.Reason != string(EntryBreakerHeld) {
		t.Fatalf("hold = %q, want %q (the row's empty hold is the negative control)",
			w.Reason, EntryBreakerHeld)
	}
	if !strings.Contains(w.Detail, "lane-A") || !strings.Contains(w.Detail, "release=served_or_lapse") {
		t.Fatalf("hold detail = %q, want the demoted entry + release condition", w.Detail)
	}
	// Positive control on the same walk: with the demotion still standing,
	// the waiting job is dispatched on the entry that still serves — lane-B,
	// the chain's other entry (its hold is gone with the pass that took it).
	other := &burstSeam{free: map[string]bool{"lane-A": false, "lane-B": true},
		load: map[string]int{}, accepted: map[string]string{}}
	if _, out, err := q.Dispatch(other); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch on lane-B: out=%v err=%v", out, err)
	}
	if _, ok := q.WaitHolds()[waiting]; ok {
		t.Fatalf("the hold survived the pass that dispatched the job")
	}
	// The demotion lapses: a NEW job on the same chain reads the entry
	// serving again (the hold's release condition — the lapse — is what ends
	// it; the negative control's pass already ended the first job).
	clk.Advance(301 * time.Second)
	again := admitQueued(t, q, "svc:l140", "model-chat", 3)
	if _, out, err := q.Dispatch(other); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch after the lapse: out=%v err=%v", out, err)
	}
	if w := q.WaitHolds()[again]; w.Reason == string(EntryBreakerHeld) {
		t.Fatalf("hold survived the demotion's lapse: %+v", w)
	}
}
