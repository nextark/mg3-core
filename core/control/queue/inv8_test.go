package queue

// INV-queue-8 internal: reservation backoff is exponential, capped, reset on
// progress, and sleeps only after the refused item's claim is returned; a
// refused loop makes at most one attempt per cap seconds. These exercise the
// BoundedBackoff machinery (unexported) and the Dispatch busy-loop seam, neither
// reachable from the external test package. The busy-loop test uses a tiny-cap
// backoff so the bounded (100-attempt) real sleep stays fast; the pacing and
// exponential/capped/reset properties are asserted directly on the backoff.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// TestInv8ExponentialCappedSteps: the backoff grows 2x from start until it hits
// the cap and then holds there.
func TestInv8ExponentialCappedSteps(t *testing.T) {
	b := NewBoundedBackoff(1, 8)        // start 1, cap 8
	want := []float64{1, 2, 4, 8, 8, 8} // next() sequence
	for i, w := range want {
		if got := b.next(); got != w {
			t.Errorf("next() step %d = %v, want %v", i, got, w)
		}
	}
}

// TestInv8StartDefaultsWhenNonPositive: NewBoundedBackoff clamps a non-positive
// start to 0.25 and a cap not above start to start*20.
func TestInv8StartDefaultsWhenNonPositive(t *testing.T) {
	b := NewBoundedBackoff(0, 0)
	if b.start != 0.25 {
		t.Errorf("start = %v, want 0.25", b.start)
	}
	if b.cap != 0.25*20 {
		t.Errorf("cap = %v, want %v", b.cap, 0.25*20)
	}
	if b.cur != 0.25 {
		t.Errorf("cur = %v, want 0.25", b.cur)
	}
}

// TestInv8ResetClearsProgress: reset() returns the current backoff to start
// after any number of refused attempts.
func TestInv8ResetClearsProgress(t *testing.T) {
	b := NewBoundedBackoff(1, 8)
	for i := 0; i < 5; i++ {
		_ = b.next()
	}
	if b.cur == 1 {
		t.Fatal("expected cur to have advanced past start before reset")
	}
	b.reset()
	if b.cur != 1 {
		t.Errorf("after reset cur = %v, want %v (start)", b.cur, 1)
	}
}

// TestInv8PacedBoundAllowsOneAttemptPerCapWindow: waitUntil reports a future
// gate for cap seconds after the first attempt, then clears (0) at the gate.
func TestInv8PacedBoundAllowsOneAttemptPerCapWindow(t *testing.T) {
	b := NewBoundedBackoff(1, 4)
	now := 1000.0

	if w := b.waitUntil(now); w != 0 {
		t.Errorf("first attempt: waitUntil = %v, want 0 (may run now)", w)
	}
	b.record(now) // last = 1000

	for _, advance := range []float64{1, 3.9} { // within cap seconds
		if w := b.waitUntil(now + advance); w != 1004 {
			t.Errorf("%v after attempt: waitUntil = %v, want %v", advance, w, 1004)
		}
	}
	for _, advance := range []float64{4, 10} { // at/after cap seconds
		if w := b.waitUntil(now + advance); w != 0 {
			t.Errorf("%v after attempt: waitUntil = %v, want 0", advance, w)
		}
	}
}

// TestInv8SleepForExponentialStartThenPacedCap: the first sleepFor returns the
// exponential start (no pacing yet); every subsequent attempt within the cap
// window is paced to the cap (one attempt per cap seconds).
func TestInv8SleepForExponentialStartThenPacedCap(t *testing.T) {
	b := NewBoundedBackoff(1, 4)
	now := 1000.0

	if d := b.sleepFor(now); d != time.Second {
		t.Errorf("first sleepFor = %v, want 1s (exponential start)", d)
	}
	b.record(now)
	if d := b.sleepFor(now); d != 4*time.Second {
		t.Errorf("second sleepFor = %v, want 4s (paced to cap)", d)
	}
	if d := b.sleepFor(now); d != 4*time.Second {
		t.Errorf("third sleepFor = %v, want 4s (paced to cap)", d)
	}
}

// TestInv8DispatchAcceptTakesNoBusyPath: a Dispatch whose seam accepts returns
// OfferAccepted, records the job as running, and does not back off.
func TestInv8DispatchAcceptTakesNoBusyPath(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarnessRegistry(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	acc := &countingSeam{accept: true}

	out, _, err := q.Dispatch(acc)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if out.Priority != 3 {
		t.Errorf("Dispatched priority = %d, want 3 (carried unchanged)", out.Priority)
	}
	if acc.calls != 1 {
		t.Errorf("seam offers = %d, want 1 (accept path does not retry)", acc.calls)
	}
	j, _ := q.Get(id)
	if j.Status != StatusRunning {
		t.Errorf("status after accept = %q, want running", j.Status)
	}
}

// TestInv8BusyLoopReturnsBusyBounded: a Dispatch against an always-Busy seam,
// with a tiny-cap backoff, runs the bounded refused loop and returns OfferBusy
// without ever accepting. This exercises the sleep-after-claim pacing on the
// real hot path.
func TestInv8BusyLoopReturnsBusyBounded(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	// start 0.1ms, cap 1ms: 100 bounded attempts of ~1ms real sleep stays fast.
	q := newHarnessBackoff(t, clk, reg, NewBoundedBackoff(0.0001, 0.001))

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	busy := &countingSeam{busy: true}

	_, outcome, err := q.Dispatch(busy)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if outcome != OfferBusy {
		t.Errorf("Dispatch outcome = %d, want OfferBusy", outcome)
	}
	if busy.calls == 0 {
		t.Fatal("busy loop never offered the job")
	}
	// The job must remain queued (never accepted) after a fully-refused loop.
	j, _ := q.Get(id)
	if j.Status != StatusQueued {
		t.Errorf("status after refused loop = %q, want queued", j.Status)
	}
}

// newHarnessBackoff composes a Queue with a caller-supplied backoff (INV-queue-8).
func newHarnessBackoff(t *testing.T, clk Clock, reg *config.Registry, bo *BoundedBackoff) *Queue {
	t.Helper()
	store := newTempStore(t, "harnessbo")
	q := newFromStore(reg, store, Options{Clock: clk, Backoff: bo})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// countingSeam records every Offer call and reports Accept or Busy.
type countingSeam struct {
	accept bool
	busy   bool
	calls  int
}

func (s *countingSeam) Offer(d wire.Dispatched) OfferOutcome {
	s.calls++
	if s.accept {
		return OfferAccepted
	}
	if s.busy {
		return OfferBusy
	}
	return OfferRefused
}

func (s *countingSeam) Cancel(jobID string) error { return nil }
