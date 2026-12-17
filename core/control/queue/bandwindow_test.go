package queue

// Band wait windows (docs/QUEUE_PLAN.md R2-R6, Packet A). Every case runs the
// real Queue over the runtime-grouping fixture (runtime_group_test.go): one
// card serving rt.a ("L", the loaded runtime) and rt.b ("F", the foreign
// one), the R2 table W = 300/900/1800/3600/7200, and full dispatch passes.
// The card switches to the runtime of the job it accepts, as a backend load
// does.

import (
	"fmt"
	"testing"
	"time"
)

// serialBatch feeds the loaded runtime one fresh job of band at a time, each
// arriving as the previous one ends, every step, and wants every pick up to
// and including the one at until (after the start) to be that fresh job. The
// job that arrives at until stays queued.
func (f *groupFixture) serialBatch(t *testing.T, band int, step, until time.Duration) {
	t.Helper()
	start := f.clk.Now()
	for i := 0; ; i++ {
		label := fmt.Sprintf("L%d", i)
		f.admit(label, "work.a", band, "")
		next := min(step, until-f.clk.Now().Sub(start))
		if next <= 0 {
			return
		}
		f.clk.Advance(next)
		if got := f.next(); got != label {
			t.Fatalf("at +%s: dispatched %q, want the serial batch's %q (the foreign job is inside its window)",
				f.clk.Now().Sub(start), got, label)
		}
	}
}

// TestSameBandForeignJobWaitsItsWindowBehindASerialBatch: L is loaded; F (P3)
// is queued at t0; a fresh L P3 job arrives every 60 s as the previous ends.
// L keeps the card through t0+1799 s and F takes it at t0+1800 s = W(3).
func TestSameBandForeignJobWaitsItsWindowBehindASerialBatch(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("F", "work.b", 3, "")
	f.serialBatch(t, 3, 60*time.Second, 1799*time.Second) // the last L pick at t0+1799
	f.clk.Advance(time.Second)
	f.want("at W(3) the foreign job is due", "F")
}

// TestP2ForeignJobGoesAtFifteenMinutes: the same at band 2 (P2 never ages:
// the due rank alone moves it): L through 899 s, F at 900 s = W(2).
func TestP2ForeignJobGoesAtFifteenMinutes(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("F", "work.b", 2, "")
	f.serialBatch(t, 2, 60*time.Second, 899*time.Second) // the last L pick at t0+899
	f.clk.Advance(time.Second)
	f.want("at W(2) the foreign job is due", "F")
}

// TestStrongerBandSwitchesAtOnce: a foreign P2 against an L P3 batch goes
// first at once (R1: a stronger band goes at the next boundary).
func TestStrongerBandSwitchesAtOnce(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("L1", "work.a", 3, "")
	f.admit("L2", "work.a", 3, "")
	f.admit("F", "work.b", 2, "")
	f.want("a stronger band at once", "F", "L1", "L2")
}

// TestBatchesAlternateNeverPingPong: ten L P3 jobs and one F P3 job queued at
// t0. F goes at t0+1800; the entry reports F loaded at T; while F's runtime
// keeps getting work no L job is picked before T+1800 (the L jobs are foreign
// now, their clock restarts at the switch, R3/R5); at T+1800 the oldest L job
// goes.
func TestBatchesAlternateNeverPingPong(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	for i := 1; i <= 10; i++ {
		f.admit(fmt.Sprintf("L%d", i), "work.a", 3, "")
	}
	f.admit("F", "work.b", 3, "")
	for i := 1; i <= 6; i++ { // L1..L6 at 0, 300, ... 1500 s
		if i > 1 {
			f.clk.Advance(300 * time.Second)
		}
		f.want("the loaded runtime's batch", fmt.Sprintf("L%d", i))
	}
	f.clk.Advance(299 * time.Second) // t0+1799
	f.want("F inside its window", "L7")
	f.clk.Advance(time.Second) // t0+1800 = T
	f.want("F is due", "F")
	if f.card.loaded != "rt.b" {
		t.Fatalf("the card reports %q loaded, want rt.b", f.card.loaded)
	}
	// F's runtime keeps getting work, one job every 60 s; the pass at T itself
	// observes the switch.
	f.admit("F0", "work.b", 3, "")
	f.want("the new runtime's batch at T", "F0")
	for i := 1; i < 30; i++ { // T+60 .. T+1740
		label := fmt.Sprintf("F%d", i)
		f.admit(label, "work.b", 3, "")
		f.clk.Advance(60 * time.Second)
		f.want("the L jobs wait their window from the switch", label)
	}
	f.admit("Flast", "work.b", 3, "")
	f.clk.Advance(60 * time.Second) // T+1800
	f.want("at T+W(3) the oldest L job goes", "L8")
}

// TestDryBatchLetsTheForeignJobGo: with nothing of the loaded runtime queued,
// a foreign job is picked at once (R5: the batch runs dry).
func TestDryBatchLetsTheForeignJobGo(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("F", "work.b", 3, "")
	f.want("a dry batch", "F")
}

// TestAgingWaitsForTheBandWindow: a P3 job queued at t0 and a P2 job of the
// same runtime queued a second later: the P2 goes first before t0+1800 = W(3);
// from then the P3 has aged into band 2, both are due, and the older goes.
func TestAgingWaitsForTheBandWindow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		at    time.Duration
		first string
	}{
		{"before W(3)", 1799 * time.Second, "P2"},
		{"at W(3)", 1800 * time.Second, "P3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, "rt.a")
			f.admit("P3", "work.a", 3, "")
			f.clk.Advance(time.Second)
			f.admit("P2", "work.a", 2, "")
			f.clk.Advance(tc.at - time.Second)
			f.want(tc.name, tc.first)
		})
	}
}

// TestDueReleasesPolicyHoldsOnlyAtTheHoldersBand: B11 kept (operator
// 2026-11-14) — a due job releases a policy hold only when its aged band is
// no weaker than the holder's; an unknown holder band releases it; a job not
// yet due releases nothing.
func TestDueReleasesPolicyHoldsOnlyAtTheHoldersBand(t *testing.T) {
	t.Parallel()
	o := &priorityOrderer{bw: stubBandWait(defaultBandWaits)}
	const t0 = 1_730_000_000.0
	p4 := Job{JobID: "p4", Priority: 4, QueuedAt: t0}
	due := t0 + float64(defaultBandWaits[3]) // the P4 has waited W(4): aged band 3
	for _, tc := range []struct {
		name   string
		now    float64
		holder int
		want   bool
	}{
		{"due, holder at its aged band", due, 3, true},
		{"due, holder weaker", due, 4, true},
		{"due, holder stronger", due, 2, false},
		{"due, holder band unknown", due, 0, true},
		{"not yet due", due - 1, 4, false},
	} {
		if got := o.dueReleases(p4, "entry-a", tc.holder, tc.now); got != tc.want {
			t.Errorf("%s: dueReleases = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestAControlRestartForgetsLostAt: lostAt lives in memory (R3): a new Queue
// over the same store starts every clock at queued_ts. Before the restart the
// L job's clock started at the switch away from rt.a and it is not due at
// t0+1800; after it, the same job is due then.
func TestAControlRestartForgetsLostAt(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	f.admit("L", "work.a", 3, "")
	f.admit("F", "work.b", 2, "")
	f.want("the stronger band switches the card", "F")
	f.clk.Advance(100 * time.Second)
	f.admit("F2", "work.b", 3, "")
	f.want("the new runtime's work; the pass records the switch", "F2")

	var l Job
	for _, j := range f.q.Ordered() {
		if f.label[j.JobID] == "L" {
			l = j
		}
	}
	if l.JobID == "" {
		t.Fatal("no queued L row")
	}
	at := l.QueuedAt + float64(defaultBandWaits[2])
	if f.q.order.due(l, "GPU-A", at) {
		t.Fatalf("before the restart the L job is due at queued_ts+W(3); its clock must start at the switch")
	}

	restarted := newFromStore(f.q.reg, f.q.store, Options{Clock: f.clk, Profiles: f.card})
	restarted.Ordered() // the first pass observes the entry
	if !restarted.order.due(l, "GPU-A", at) {
		t.Fatalf("after the restart the L job is not due at queued_ts+W(3): the forgotten lostAt must leave queued_ts")
	}
}
