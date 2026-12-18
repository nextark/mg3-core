package cmdcore

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A waiting row counts down to the queue's own advisory earliest start (the
// estimator's window, INV-queue-16): the number says WHEN, replacing whatever
// hold word the row carried. No window (StartsIn < 0, Go's absence), a bound
// already inside this second, or a running row leaves the word / WAITING as it
// is — nothing to count.
func TestHeldRowCountsDownToTheQueuedStart(t *testing.T) {
	t.Parallel()
	held := MapQueueRow(state.QueueItem{
		JobID: "j1", Subject: "root", Priority: 4, QueuedAt: 100,
		Hold: "capacity_held", StartsIn: 185.4,
	}, 200)
	if held.Waits != "3m" {
		t.Errorf("held row = %q, want the countdown 3m", held.Waits)
	}
	// The countdown is not only for held rows: nothing holding a row anymore
	// (no hold) still counts down when the queue names a start.
	free := MapQueueRow(state.QueueItem{JobID: "j2", Priority: 1, StartsIn: 75}, 200)
	if free.Waits != "1m" {
		t.Errorf("unheld waiting row = %q, want the countdown 1m", free.Waits)
	}
	// Absence stays absence: the word, never a fabricated number.
	noWindow := MapQueueRow(state.QueueItem{JobID: "j3", Priority: 1, Hold: "runtime_group_deferred"}, 200)
	if noWindow.Waits != "BATCH FIRST" {
		t.Errorf("no window = %q, want the hold word", noWindow.Waits)
	}
	// A row with no hold and no window reads WAITING at the pane (composeQueueRows
	// defaults it); MapQueueRow leaves it empty.
	waiting := MapQueueRow(state.QueueItem{JobID: "j4", Priority: 2}, 200)
	if waiting.Waits != "" {
		t.Errorf("no hold, no window = %q, want the empty pre-default state", waiting.Waits)
	}
	// A bound of exactly zero (could start now) is also nothing to count.
	zero := MapQueueRow(state.QueueItem{JobID: "j5", Priority: 1, Hold: "lease_held", StartsIn: 0}, 200)
	if zero.Waits != "CARD HELD" {
		t.Errorf("zero window = %q, want the hold word", zero.Waits)
	}
	// Running rows never carry a countdown, held or not.
	run := MapQueueRow(state.QueueItem{JobID: "j6", Running: true, Priority: 1, StartedAt: 150, StartsIn: 30}, 200)
	if run.Waits != "" {
		t.Errorf("running row = %q, want no state word", run.Waits)
	}
}

// The countdown words carry the same shape a waiting age reads ("58s", "4m",
// "2h") and never a negative: the bound is floored at zero.
func TestHoldCountdownWords(t *testing.T) {
	t.Parallel()
	cases := []struct {
		secs float64
		want string
	}{
		{58.2, "58s"},
		{180, "3m"},
		{7260, "2h"},
		{0, "0s"},
		{-5, "0s"},
	}
	for _, tc := range cases {
		if got := string(pane.AppendHoldIn(nil, tc.secs)); got != tc.want {
			t.Errorf("AppendHoldIn(%v) = %q, want %q", tc.secs, got, tc.want)
		}
	}
}

// The capacity gate's two named refusals have plain words on the wall (the
// rows spec's vocabulary does not list them — the queue fills them in — but
// the live rows read carries them, operator 2026-12-07/09 amendments): a raw
// CAPACITY_HELD on the wall was the symptom.
func TestCapacityRefusalsHavePlainWords(t *testing.T) {
	t.Parallel()
	if w := holdWords("capacity_held", "card-b"); w != "FULL" {
		t.Errorf("capacity_held = %q, want FULL", w)
	}
	if w := holdWords("model_held", "card-b"); w != "MODEL BUSY" {
		t.Errorf("model_held = %q, want MODEL BUSY", w)
	}
	// Unknown words still show as themselves (the contract's visibility rule).
	if w := holdWords("some_new_hold", ""); w != "SOME_NEW_HOLD" {
		t.Errorf("unknown hold = %q, want the raw word", w)
	}
}

// The grace (operator 2026-12-15: "Count from when it is finished, while it is
// running do the colored vibrating, after you do the fade away"): a running row
// carries its job id (so noteFinished can find its row when the job leaves the
// running set); a waiting row carries none. The age column is always the run age.
func TestRunningRowCarriesTheGraceClock(t *testing.T) {
	t.Parallel()
	k := NewCore("grace", nil, nil)
	k.clock = time.Unix(1000, 0)
	k.queue = []state.QueueItem{
		{JobID: "r1", Running: true, Priority: 1, StartedAt: 900},
		{JobID: "r2", Running: true, Priority: 1, StartedAt: 950},
		{JobID: "w1", Priority: 1, QueuedAt: 900, StartsIn: 120},
	}
	k.composeQueueRows()
	var running []qrow
	for i := range k.qrows {
		if k.qrows[i].running {
			running = append(running, k.qrows[i])
		}
	}
	// Every running row carries its job id (the grace clock's key) and its run
	// age; a waiting row carries no job id.
	if len(running) != 2 {
		t.Fatalf("running rows = %d, want 2", len(running))
	}
	for _, qr := range running {
		if qr.jobID == "" {
			t.Errorf("running row = %+v, want its job id (the grace clock)", qr)
		}
		if qr.age == "" {
			t.Errorf("running row = %+v, want its run age", qr)
		}
	}
	if running[0].jobID != "r1" || running[1].jobID != "r2" {
		t.Errorf("running job ids = %q,%q, want r1,r2", running[0].jobID, running[1].jobID)
	}
	// The age column is the run age, never the bound: r1 ran 100 s -> "1m".
	if running[0].age != "1m" {
		t.Errorf("r1 age = %q, want the run age 1m", running[0].age)
	}
	var waiting qrow
	for i := range k.qrows {
		if !k.qrows[i].running {
			waiting = k.qrows[i]
		}
	}
	if waiting.jobID != "" {
		t.Errorf("waiting row = %+v, want no job id (no grace clock)", waiting)
	}
}

// The grace (operator 2026-12-15: "Count from when it is finished ... after you
// do the fade away"): a job the gateway reported running and then stopped
// reporting becomes a GHOST — the wall carries its row forward and the grace
// counts from the finish the wall observed. The ghost's ink fades toward the
// glass over graceSpan with a per-second breath, and leaves when the grace runs
// out. noteFinished records the finish; graceScale reads it.
func TestGraceCountsFromTheObservedFinish(t *testing.T) {
	t.Parallel()
	k := NewCore("grace", nil, nil)
	k.clock = time.Unix(1000, 0)
	// A job running in the previous snapshot, gone now: it finished.
	prev := []state.QueueItem{
		{JobID: "r1", Running: true, Priority: 1, StartedAt: 900},
	}
	prevRows := []qrow{
		{state: "MODEL-A", who: "coder", prio: "P1", age: "1m", running: true, jobID: "r1", count: 1},
	}
	k.queue = []state.QueueItem{} // the job is gone: it finished
	k.noteFinished(prev, prevRows)
	if len(k.ghosts) != 1 {
		t.Fatalf("ghosts = %d, want 1 (the finished job carried forward)", len(k.ghosts))
	}
	g := k.ghosts[0]
	if g.jobID != "r1" || g.who != "coder" {
		t.Errorf("ghost = %+v, want the finished job's last row identity", g)
	}
	if g.finishedAt != 1000 {
		t.Errorf("ghost finishedAt = %v, want the observed finish 1000", g.finishedAt)
	}
	// The grace counts from the finish: at the finish the row is at full ink
	// (grace 1), mid-span it has drained, past the span it is gone.
	k.clock = time.Unix(1000, 0)
	if s := k.graceScale(g.finishedAt); s < graceFloor-0.01 || s > 1 {
		t.Errorf("at the finish = %v, want within [%v, 1]", s, graceFloor)
	}
	k.clock = time.Unix(1000+int64(graceSpan)/2, 0)
	mid := k.graceScale(g.finishedAt)
	if mid >= 1 || mid <= graceFloor {
		t.Errorf("mid-span = %v, want drained but above the floor", mid)
	}
	k.clock = time.Unix(1000+int64(graceSpan)+1, 0)
	if s := k.graceScale(g.finishedAt); s != 0 {
		t.Errorf("past the span = %v, want 0 (the row leaves)", s)
	}
	// A ghost whose grace has run out is dropped on the next noteFinished.
	k.noteFinished(nil, nil)
	if len(k.ghosts) != 0 {
		t.Errorf("ghosts after the grace ran out = %d, want 0 (the row leaves)", len(k.ghosts))
	}
}

// The grace (operator 2026-12-15): a finished row's breath fades the row toward
// the glass, floored so it stays readable, and moves every frame. The scale moves
// (the breath rides the pane's life clock), so the fade is visible, not a static
// level.
func TestGraceScaleBreathesAndMoves(t *testing.T) {
	t.Parallel()
	k := NewCore("grace", nil, nil)
	k.clock = time.Unix(1000, 0)
	finishedAt := 1000.0
	advance := func(d time.Duration) { k.Base.Advance(d.Seconds(), false) }
	// Mid-span: the breath fades the row, and the scale moves every frame.
	k.clock = time.Unix(1000+int64(graceSpan)/2, 0)
	advance(0)
	b1 := k.graceScale(finishedAt)
	advance(500 * time.Millisecond)
	b2 := k.graceScale(finishedAt)
	if b1 == b2 {
		t.Errorf("grace scale did not breathe: %v == %v (the fade is invisible)", b1, b2)
	}
	if b1 < graceFloor-0.01 || b1 > 1 {
		t.Errorf("grace scale = %v, want within [%v, 1] (the floor keeps it readable)", b1, graceFloor)
	}
	// Fully drained (the grace ran out): the scale is 0 (the row leaves).
	k.clock = time.Unix(1000+int64(graceSpan)+1, 0)
	if s := k.graceScale(finishedAt); s != 0 {
		t.Errorf("drained = %v, want 0", s)
	}
}

// The three states read apart at a glance (operator 2026-12-15): a RUNNING row
// goes the warm orange and a finished ghost goes the running accent (blue), while
// a waiting row stays the dim resting ink. The state and who columns of a running
// row are distinct hues (orange state, blue who), and the priority band is the
// notable (warm gold) — never the same as the running state's orange — so a
// running P1 row's columns never collapse into one color.
func TestQueueRowStatesReadApart(t *testing.T) {
	t.Parallel()
	th := panetest.Theme()
	// A running row's state is the warm orange; its who the accent (blue).
	if stateColor(true, false, th) != th.Warn {
		t.Errorf("running state = %v, want the warm orange %v", stateColor(true, false, th), th.Warn)
	}
	if whoColor(true, false, th) != th.Active {
		t.Errorf("running who = %v, want the accent %v", whoColor(true, false, th), th.Active)
	}
	// A finished ghost's state and who are the accent (blue): one blue thing fading.
	if stateColor(false, true, th) != th.Active {
		t.Errorf("grace state = %v, want the accent %v", stateColor(false, true, th), th.Active)
	}
	if whoColor(false, true, th) != th.Active {
		t.Errorf("grace who = %v, want the accent %v", whoColor(false, true, th), th.Active)
	}
	// A waiting row's state and who are the dim resting ink.
	if stateColor(false, false, th) != th.TextDim {
		t.Errorf("waiting state = %v, want the dim %v", stateColor(false, false, th), th.TextDim)
	}
	if whoColor(false, false, th) != th.TextDim {
		t.Errorf("waiting who = %v, want the dim %v", whoColor(false, false, th), th.TextDim)
	}
	// The running row's columns are distinct hues: the orange (state) is not the
	// accent (who), and the notable (priority) is not the orange (state).
	if th.Warn == th.Active {
		t.Fatalf("test theme has Warn == Active; the distinction cannot be checked")
	}
	if prioColor("P1", th) != th.Notable {
		t.Errorf("P1 priority = %v, want the notable %v", prioColor("P1", th), th.Notable)
	}
	if prioColor("P1", th) == stateColor(true, false, th) {
		t.Errorf("P1 priority = the running orange: a running P1 row reads as one color")
	}
	if stateColor(true, false, th) == whoColor(true, false, th) {
		t.Errorf("running state == who: the row reads as one color")
	}
}
