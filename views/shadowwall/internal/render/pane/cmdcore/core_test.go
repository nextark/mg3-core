package cmdcore

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func coreView(h state.CommandHero, waiting int, online bool, fresh state.Freshness) state.View {
	return panetest.View(&state.Snapshot{
		Command: state.CommandCore{
			Hero: h, Persona: "MG3", Model: "model-demo",
			WaitingTurns: waiting, PaceTokPerSec: 42, AvgJobS: 84, AvgJobKnown: true, BackendOnline: online,
		},
		Fresh: fresh,
	})
}

func TestCoreHeroChanges(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	k := NewCore("cmdcore", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 400, H: 300}
	answering := panetest.Frame(t, k, r, coreView(state.CommandAnswering, 3, true, panetest.Fresh()), 10)
	offline := panetest.Frame(t, k, r, coreView(state.CommandOffline, 0, false, panetest.Fresh()), 10)
	if panetest.Diff(answering, offline) == 0 {
		t.Fatal("hero state change invisible")
	}
	if !panetest.HasColor(answering, panetest.Theme().Active, 6) {
		t.Fatal("answering not in active color")
	}
	if !panetest.HasColor(offline, panetest.Theme().Crit, 6) {
		t.Fatal("offline not in crit color")
	}
	// Waiting turns render in warn when queued.
	queued := panetest.Frame(t, k, r, coreView(state.CommandQueued, 5, true, panetest.Fresh()), 10)
	if !panetest.HasColor(queued, panetest.Theme().Warn, 6) {
		t.Fatal("queued/waiting not in warn color")
	}
}

// The queue's title row carries the honest stats (operator 2026-12-10): the
// running and waiting totals — counted over the rows, batches included — and the
// queue's own earliest advisory start counting down (NEXT, INV-queue-16). A
// standing deploy drain adds its deadline (DRAIN, INV-queue-24) and outranks
// NEXT when the two cannot both fit: a freeze holds the whole queue. The
// RELOADS and AVG segments came out: the operator could not use them.
func TestQueueStatsLine(t *testing.T) {
	t.Parallel()
	_, mono := panetest.Fonts(t)
	a := mono.Atlas(20)
	k := NewCore("stats", nil, nil)
	k.clock = time.Unix(1000, 0)
	k.queue = []state.QueueItem{
		{JobID: "r1", Running: true, Priority: 1},
		{JobID: "r2", Running: true, Priority: 1},
		{JobID: "w1", Priority: 1, QueuedAt: 900, StartsIn: 120},
		{JobID: "w2", Priority: 1, QueuedAt: 910, StartsIn: 60},
	}
	k.composeQueueRows()
	// The totals count jobs, not rows: the two identical running jobs batch
	// into one row with count 2, and the stats still read 2 RUNNING.
	line := string(k.statsLine(make([]byte, 0, 64), 1<<20, a))
	if line != "2 RUNNING · 2 WAITING · NEXT 1m" {
		t.Errorf("stats = %q", line)
	}
	// The standing drain adds its own countdown to its deadline, ahead of NEXT:
	// a freeze holds the whole queue, the window is advisory.
	k.drain = &state.QueueDrain{SinceUnix: 900, UntilUnix: 1600}
	line = string(k.statsLine(make([]byte, 0, 128), 1<<20, a))
	if line != "2 RUNNING · 2 WAITING · DRAIN 10m · NEXT 1m" {
		t.Errorf("stats with drain = %q", line)
	}
	// The drain's own deadline is the countdown: once it has passed, the
	// freeze's word reads due (0s), never a negative — until the gateway
	// releases it.
	k.drain = &state.QueueDrain{SinceUnix: 900, UntilUnix: 950}
	if line := string(k.statsLine(make([]byte, 0, 128), 1<<20, a)); line != "2 RUNNING · 2 WAITING · DRAIN 0s · NEXT 1m" {
		t.Errorf("passed drain = %q", line)
	}
	// A standing card lock (docs/plans/CARD_LOCK.md): the banner word beside
	// the DRAIN countdown — the lock's <ENGINE>-LOCK reason while one stands,
	// nothing when none does.
	k.drain = &state.QueueDrain{SinceUnix: 900, UntilUnix: 1600}
	k.lockWord = "ENGINE-LOCK"
	line = string(k.statsLine(make([]byte, 0, 128), 1<<20, a))
	if line != "2 RUNNING · 2 WAITING · DRAIN 10m · ENGINE-LOCK · NEXT 1m" {
		t.Errorf("stats with lock = %q", line)
	}
	// No lock stands: the word is absent, the line reads as before.
	k.lockWord = ""
	line = string(k.statsLine(make([]byte, 0, 128), 1<<20, a))
	if line != "2 RUNNING · 2 WAITING · DRAIN 10m · NEXT 1m" {
		t.Errorf("stats without lock = %q", line)
	}
	// The lock word gives way before NEXT when the line cannot fit (the width
	// holds totals + DRAIN + the word, NEXT alone does not), and the totals
	// never give.
	k.lockWord = "ENGINE-LOCK"
	if line := string(k.statsLine(make([]byte, 0, 128), a.MeasureString("2 RUNNING · 2 WAITING · DRAIN 10m · ENGINE-LOCK"), a)); line != "2 RUNNING · 2 WAITING · DRAIN 10m · ENGINE-LOCK" {
		t.Errorf("lock-outranks-next = %q", line)
	}
	k.lockWord = ""
	// No window named, no freeze: the line stops at the totals.
	k2 := NewCore("stats2", nil, nil)
	k2.clock = time.Unix(1000, 0)
	k2.queue = []state.QueueItem{{JobID: "w", Priority: 1, QueuedAt: 900}}
	k2.composeQueueRows()
	if line := string(k2.statsLine(make([]byte, 0, 64), 1<<20, a)); line != "0 RUNNING · 1 WAITING" {
		t.Errorf("bare stats = %q", line)
	}
	// A line that cannot fit gives way segment by segment: with a width that
	// holds only the totals, the countdowns drop rather than clip.
	tight := k.statsLine(make([]byte, 0, 64), a.MeasureString("2 RUNNING · 2 WAITING"), a)
	if line := string(tight); line != "2 RUNNING · 2 WAITING" {
		t.Errorf("tight width = %q, want the totals alone", line)
	}
	// DRAIN outranks NEXT when both cannot fit: the freeze holds the whole
	// queue, the window is advisory. (A standing drain, not the passed one.)
	k.drain = &state.QueueDrain{SinceUnix: 900, UntilUnix: 1600}
	mid := k.statsLine(make([]byte, 0, 128), a.MeasureString("2 RUNNING · 2 WAITING · DRAIN 10m"), a)
	if line := string(mid); line != "2 RUNNING · 2 WAITING · DRAIN 10m" {
		t.Errorf("drain-outranks-next = %q", line)
	}
}

func TestCoreStaleDims(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	k := NewCore("cmdcore", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 400, H: 300}
	live := panetest.Frame(t, k, r, coreView(state.CommandAnswering, 3, true, panetest.Fresh()), 10)
	stale := panetest.Frame(t, k, r, coreView(state.CommandAnswering, 3, true, panetest.Aged(90*time.Second)), 10)
	if panetest.Diff(live, stale) == 0 {
		t.Fatal("stale frame identical")
	}
	body := render.Rect{Y: k.TitleBottom(r), W: r.W, H: r.H - k.TitleBottom(r)}
	if l := panetest.MaxLumIn(stale, body); l > 130 {
		t.Fatalf("stale content not dimmed: %v", l)
	}
	if !panetest.HasColor(stale, panetest.Theme().Warn, 3) {
		t.Fatal("undimmed stale label missing")
	}
}
