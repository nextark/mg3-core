package queue

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// The queue metrics (docs/QUEUE_PLAN.md §7 Packet E): the switch log's full
// switch time, the band waits against their windows, the measured load
// medians, and the daily evidence line.

// TestSwitchTimeRunsFromTheChangeAwayToTheFirstAccept: on a remote entry the
// profile switches between jobs (away, loaded, then the first accept: first
// accept minus the change away); on a local card the job is accepted first
// and the slot loads its runtime (the accept that triggered it until loaded).
// The first observation of an entry is its state at start, never a switch.
func TestSwitchTimeRunsFromTheChangeAwayToTheFirstAccept(t *testing.T) {
	t.Parallel()
	l := newSwitchLog(1000)
	l.observe("remote", "a", 1000)      // the state at start
	l.observe("remote", "", 1010)       // a unloads
	l.observe("remote", "b", 1040)      // b reported loaded
	l.accept("remote", "b", 1005, 1050) // its first job, waiting since before the switch
	l.accept("remote", "b", 1005, 1070) // a later job times nothing

	l.observe("local", "x", 1000)
	l.accept("local", "y", 1090, 1100) // a job for y taken while x is loaded
	l.observe("local", "y", 1180)      // x replaced by y in one report
	l.observe("local", "", 1300)       // another claimant takes the card
	l.observe("local", "y", 1400)      // y reloaded with nothing waiting
	l.accept("local", "y", 1450, 1460) // a job that arrived after the load

	st, observed := l.stats(1500)
	if r := st["remote"]; r.switches24h != 1 || r.switchSecs24h != 40 {
		t.Fatalf("remote = %+v, want one switch of 40 s (first accept 1050 - away 1010)", r)
	}
	if r := st["local"]; r.switches24h != 2 || r.switchSecs24h != 180 || r.switchSecsMedian24h != 90 {
		t.Fatalf("local = %+v, want two switches: 80 s (loaded 1180 - accept 1100) and 100 s (loaded 1400 - away 1300: its job came after the load)", r)
	}
	if strings.Join(observed, ",") != "local,remote" {
		t.Fatalf("observed = %v", observed)
	}
	if st, _ := l.stats(1000 + metricsHourSecs + 100); st["remote"].switches1h != 0 || st["remote"].switches24h != 1 {
		t.Fatalf("an hour later = %+v, want 0 in the hour and 1 in the day", st["remote"])
	}
	if st, _ := l.stats(1040 + metricsDaySecs + 1); st["remote"].switches24h != 0 {
		t.Fatalf("a day later the record is gone: %+v", st["remote"])
	}
}

// profileBoard is a ProfileReadiness whose per-entry report a test changes.
type profileBoard struct {
	mu     sync.Mutex
	loaded map[string]string
}

func (p *profileBoard) set(entry, rt string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loaded[entry] = rt
}

func (p *profileBoard) EntryProfile(entry string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loaded[entry]
}

func (p *profileBoard) LoadedProfile(Job) string { return "" }

// TestMetricsReadSwitchesWaitsAndLoads drives the queue: the switch log reads
// every registry entry at every pass (no queued work needed), the band waits
// come from the store's started jobs against W(band), and the load median
// from the telemetry of generations that loaded their backend.
func TestMetricsReadSwitchesWaitsAndLoads(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_795_600_000, 0))
	board := &profileBoard{loaded: map[string]string{idleEntry: "model-coding"}}
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "metrics"), Options{Clock: clk, Profiles: board})
	t.Cleanup(func() { _ = q.Close() })
	seam := newIdleSeam()

	dispatchIdle(t, q, seam) // first observation: the state at start
	board.set(idleEntry, "")
	clk.Advance(10 * time.Second)
	dispatchIdle(t, q, seam)
	board.set(idleEntry, "model-chat")
	clk.Advance(20 * time.Second)
	dispatchIdle(t, q, seam)

	// A P3 job that waited 2000 s (over W(3) = 1800) and one that waited 10 s.
	slow := admitLabeled(t, q, "svc", "model-chat", "", 3)
	clk.Advance(2000 * time.Second)
	if out := dispatchIdle(t, q, seam); out != OfferAccepted {
		t.Fatalf("dispatch = %v", out)
	}
	if _, err := q.CompleteResult(wire.Result{JobID: slow, Payload: json.RawMessage(`{"ok":true}`),
		Timings: &wire.Timings{PromptTokens: 10, GeneratedTokens: 5, SwitchMs: 4200,
			KVClassAtStart: wire.KVClassCold, Model: "model-chat", Card: idleEntry}}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	seam.busy = map[string]bool{}
	admitLabeled(t, q, "svc", "model-chat", "", 3)
	clk.Advance(10 * time.Second)
	if out := dispatchIdle(t, q, seam); out != OfferAccepted {
		t.Fatalf("dispatch = %v", out)
	}

	m, err := q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if m.Since != 1_795_600_000 || m.IdleWithWorkAlarmSecs != 120 || m.Render != (RenderMetrics{}) {
		t.Fatalf("metrics head = since %v alarm %d render %+v", m.Since, m.IdleWithWorkAlarmSecs, m.Render)
	}
	var e *EntryMetrics
	for i := range m.Entries {
		if m.Entries[i].Entry == idleEntry {
			e = &m.Entries[i]
		}
	}
	// The switch: away at +10, model-chat loaded at +30; its first job arrived
	// after the load, so the switch took 20 s.
	if e == nil || e.Loaded != "model-chat" || e.Switches24h != 1 || e.Switches1h != 1 || e.SwitchSecs24h != 20 ||
		fmt.Sprint(e.LoadMsMedian) != "map[model-chat:4200]" {
		t.Fatalf("entry = %+v, want model-chat loaded, one 20 s switch, load median 4200 ms", e)
	}
	if len(m.Bands) != 5 {
		t.Fatalf("bands = %+v, want 1..5", m.Bands)
	}
	b3 := m.Bands[2]
	if b3.Band != 3 || b3.WindowSecs != 1800 || b3.Started24h != 2 || b3.OverWindow24h != 1 ||
		b3.WaitMaxSecs != 2000 || b3.WaitP50Secs != 10 || b3.WaitP95Secs != 2000 {
		t.Fatalf("band 3 = %+v, want 2 started, one over its 1800 s window", b3)
	}
	if b1 := m.Bands[0]; b1.WindowSecs != 300 || b1.Started24h != 0 {
		t.Fatalf("band 1 = %+v, want an empty band with its window", b1)
	}
}

// TestDailyLineAtLocalMidnight: the first pass after the start notes the day;
// the first pass of the next local day writes one queue_daily line.
func TestDailyLineAtLocalMidnight(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Date(2026, 11, 25, 23, 59, 0, 0, time.UTC))
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "daily"), Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	var lines []string
	q.metrics.loc = time.UTC
	q.metrics.logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	seam := newIdleSeam()
	dispatchIdle(t, q, seam)
	clk.Advance(30 * time.Second)
	dispatchIdle(t, q, seam)
	if len(lines) != 0 {
		t.Fatalf("lines before midnight = %v", lines)
	}
	clk.Advance(time.Minute)
	dispatchIdle(t, q, seam)
	dispatchIdle(t, q, seam)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "queue_daily day=2026-11-25 switches=0 switch_secs=0 over_window=0 idle_with_work_secs=0 stalled=0") {
		t.Fatalf("lines after midnight = %v, want one queue_daily line for the day that ended", lines)
	}
}
