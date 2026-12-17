package queue

// INV-queue-24 the deploy drain: while a drain stands, a queued job below band
// 1 waits in the MaintenanceHold policy hold; band 1 dispatches as ever; the
// drain ends at its release or its deadline, and is refused past the
// starvation bound.

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDrainHoldsBelowBandOneAndSparesBandOne(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	p3 := admitQueued(t, q, "s-p3", "model-coding", 3)
	if _, err := q.Drain(clk.Now().Add(10*time.Minute), "test deploy"); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if id, ok := dispatchFirst(t, q); id != "" || ok {
		t.Fatalf("a P3 job dispatched under a drain: %q", id)
	}
	if w := q.WaitHolds()[p3]; w.Reason != string(MaintenanceHold) {
		t.Fatalf("the held P3 job's wait reason = %q, want %q", w.Reason, MaintenanceHold)
	}
	p1 := admitQueued(t, q, "s-p1", "model-coding", 1)
	if id, ok := dispatchFirst(t, q); id != p1 || !ok {
		t.Fatalf("under a drain dispatched %q (accepted %v), want the P1 job %s", id, ok, p1)
	}
	if !q.ReleaseDrain() {
		t.Fatal("ReleaseDrain reported no standing drain")
	}
	if id, ok := dispatchFirst(t, q); id != p3 || !ok {
		t.Fatalf("after release dispatched %q (accepted %v), want the P3 job %s", id, ok, p3)
	}
	if q.ReleaseDrain() {
		t.Fatal("a second ReleaseDrain reported a standing drain")
	}
}

func TestDrainEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	p4 := admitQueued(t, q, "s-p4", "model-chat", 4)
	if _, err := q.Drain(clk.Now().Add(10*time.Minute), "test deploy"); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	clk.Advance(10*time.Minute - time.Second)
	if id, _ := dispatchFirst(t, q); id != "" {
		t.Fatalf("dispatched %q a second before the drain's deadline", id)
	}
	clk.Advance(time.Second)
	if st := q.DrainStatus(); st.Active {
		t.Fatalf("DrainStatus at the deadline = %+v, want none", st)
	}
	if id, ok := dispatchFirst(t, q); id != p4 || !ok {
		t.Fatalf("at the deadline dispatched %q (accepted %v), want %s", id, ok, p4)
	}
}

func TestDrainRefusesWithoutReasonInThePastOrPastTheBound(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, loadRegistryWithBandWaits(t, defaultBandWaits))
	now := clk.Now()
	cases := []struct {
		name   string
		until  time.Time
		reason string
		want   error
	}{
		{"no reason", now.Add(time.Minute), "", ErrDrainReason},
		{"now", now, "deploy", ErrDrainPast},
		{"past", now.Add(-time.Minute), "deploy", ErrDrainPast},
		{"past the P2 window", now.Add(901 * time.Second), "deploy", ErrDrainBound},
	}
	for _, c := range cases {
		if _, err := q.Drain(c.until, c.reason); !errors.Is(err, c.want) {
			t.Errorf("%s: Drain err = %v, want %v", c.name, err, c.want)
		}
	}
	if st := q.DrainStatus(); st.Active {
		t.Fatalf("a refused drain stands: %+v", st)
	}
}

// TestDrainDeadlineIsBoundedByTheP2Window: a drain holds bands 2-5, so its
// deadline may not pass the shortest of their windows, min W(2..5): P2's
// 15 minutes with the defaults (QUEUE_PLAN A.2-10); the refusal names the
// window. A table whose shortest held window is another band's moves the
// bound there.
func TestDrainDeadlineIsBoundedByTheP2Window(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		w     [5]int
		limit int
		names string
	}{
		{"defaults: P2 15 min", defaultBandWaits, 900, "P2 window (900s)"},
		{"a shorter P4 window", [5]int{300, 900, 1800, 600, 7200}, 600, "P4 window (600s)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			clk := NewFakeClock(time.Unix(1_730_000_000, 0))
			q := newHarnessRegistry(t, clk, loadRegistryWithBandWaits(t, c.w))
			now := clk.Now()
			limit := time.Duration(c.limit) * time.Second
			_, err := q.Drain(now.Add(limit+time.Second), "deploy")
			if !errors.Is(err, ErrDrainBound) || !strings.Contains(err.Error(), c.names) {
				t.Fatalf("Drain one second past the window: err = %v, want %v naming the %s", err, ErrDrainBound, c.names)
			}
			st, err := q.Drain(now.Add(limit), "deploy")
			if err != nil || !st.Active || !st.Until.Equal(now.Add(limit)) || st.Reason != "deploy" {
				t.Fatalf("a drain at the window = %+v, %v; want it standing", st, err)
			}
		})
	}
}

// A deployer moving its own deadline does not restart the hold's age: a held
// job is released when the drain, counted from its first call, is as old as
// the job's band window (INV-queue-7), however often the deadline moved.
func TestAReplacedDrainKeepsItsStart(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	start := clk.Now()
	p2 := admitQueued(t, q, "s-p2", "model-coding", 2) // W(2) = 900 s
	if _, err := q.Drain(start.Add(10*time.Minute), "test deploy"); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	clk.Advance(8 * time.Minute)
	st, err := q.Drain(clk.Now().Add(10*time.Minute), "test deploy") // the deadline moves to minute 18
	if err != nil {
		t.Fatalf("the replacing Drain: %v", err)
	}
	if !st.Since.Equal(start) {
		t.Fatalf("the replaced drain stands since %s, want its first call %s", st.Since, start)
	}
	clk.Advance(7*time.Minute - time.Second) // minute 15 less a second: inside W(2)
	if id, _ := dispatchFirst(t, q); id != "" {
		t.Fatalf("dispatched %q before the P2 window ran out", id)
	}
	clk.Advance(time.Second) // minute 15: the drain is as old as W(2); its deadline is minute 18
	if id, ok := dispatchFirst(t, q); id != p2 || !ok {
		t.Fatalf("at the P2 window dispatched %q (accepted %v), want the held P2 job %s", id, ok, p2)
	}
}
