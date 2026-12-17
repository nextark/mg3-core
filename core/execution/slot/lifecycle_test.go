package slot

// The Device-A lifecycle verbs' actor serial fence (review 2026-12-11 blocker
// 1, CORE_REQUESTS 2026-12-11 L307). The review's reservation requirement:
// "Fence new offers while the actor verifies its own acquiring/running/
// quiescing state and performs the transition." The actor is the outstanding-
// work fence: a lifecycle verb (stop/start) against a slot that is NOT idle is
// refused switch_not_idle and the device is NEVER touched (a live generation,
// an open boundary or an in-flight acquire is never interrupted by a device
// stop); only an idle slot performs the transition, in its own goroutine (the
// spawnRecover idiom — the actor goroutine never blocks on device I/O), and
// reports the correlated result (the device drain proof).
//
// This file pins the fence at the actor's authoritative boundary (the slot
// package's own state machine): the busy phases refuse with zero device calls,
// the idle phase performs exactly one verified transition, a second verb during
// an in-flight transition is refused lifecycle_busy (single flight), and the
// device verb runs OFF the actor goroutine (offers keep flowing).

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// lifecycleResultRecorder captures the correlated results the actor emits.
type lifecycleResultRecorder struct {
	mu      sync.Mutex
	results []wire.LifecycleResult
}

func (r *lifecycleResultRecorder) add(res wire.LifecycleResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, res)
}

func (r *lifecycleResultRecorder) all() []wire.LifecycleResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wire.LifecycleResult(nil), r.results...)
}

// TestLifecycleVerbAgainstABusySlotIsRefusedWithZeroDeviceCalls is the fence's
// core: a lifecycle verb against a slot that is NOT idle (running, quiescing or
// mid-acquire) is refused switch_not_idle and the device is NEVER touched — a
// live generation, an open boundary or an in-flight acquire is never interrupted
// by a device stop. Every busy phase answers switch_not_idle with zero device
// calls and leaves the phase untouched.
func TestLifecycleVerbAgainstABusySlotIsRefusedWithZeroDeviceCalls(t *testing.T) {
	t.Parallel()
	for _, phase := range []Phase{PhaseAcquiring, PhaseRunning, PhaseQuiescing} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			cl := &wakeTestClient{}
			var deviceCalls atomic.Int32
			states := &wakeStateRecorder{}
			results := &lifecycleResultRecorder{}
			opts := wakeOptions(states, make(chan wire.OfferAck, 4))
			opts.LifecycleResult = results.add
			a, err := New("s", "", cl, opts)
			if err != nil {
				t.Fatal(err)
			}
			st := &state{card: "", phase: phase, runningJobID: "j1"}
			// The device verb would be a device stop; it must NEVER run.
			a.step(st, lifecycleEvent{verb: "stop", run: func(context.Context) error {
				deviceCalls.Add(1)
				return nil
			}})
			if got := deviceCalls.Load(); got != 0 {
				t.Fatalf("phase %s: device calls = %d, want 0 (a busy slot is never stopped)", phase, got)
			}
			if st.phase != phase {
				t.Fatalf("phase = %s, want %s untouched (the fence never disturbs the slot)", st.phase, phase)
			}
			res := results.all()
			if len(res) != 1 {
				t.Fatalf("phase %s: results = %d, want exactly 1 (the named refusal)", phase, len(res))
			}
			// The actor serves no named entry here (New("s",...) with no Entry
			// option), so the result's Entry is "" — compared, never interpreted.
			if res[0].OK || res[0].Reason != "switch_not_idle" || res[0].Verb != "stop" {
				t.Fatalf("phase %s: result = %+v, want switch_not_idle refusal for stop", phase, res[0])
			}
		})
	}
}

// TestLifecycleVerbAgainstAnIdleSlotPerformsOneVerifiedStop: an idle slot
// performs the transition EXACTLY ONCE (the device drain proof) and reports the
// correlated OK result. The verb runs OFF the actor goroutine (the spawnRecover
// idiom), so the actor goroutine returns promptly and offers keep flowing.
func TestLifecycleVerbAgainstAnIdleSlotPerformsOneVerifiedStop(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{}
	var deviceCalls atomic.Int32
	states := &wakeStateRecorder{}
	results := &lifecycleResultRecorder{}
	opts := wakeOptions(states, make(chan wire.OfferAck, 4))
	opts.LifecycleResult = results.add
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "", phase: PhaseIdle}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	a.step(st, lifecycleEvent{verb: "stop", run: func(context.Context) error {
		deviceCalls.Add(1)
		started <- struct{}{}
		<-release // the device verb hangs (it must not block the actor)
		return nil
	}})
	waitSignal(t, "the idle stop's device verb start", started)
	// The actor goroutine returned (the verb is off it): offers keep flowing.
	if st.phase != PhaseIdle {
		t.Fatalf("phase = %s, want idle (the lifecycle verb never changes the phase)", st.phase)
	}
	if got := deviceCalls.Load(); got != 1 {
		t.Fatalf("device calls = %d, want exactly 1 (one verified stop)", got)
	}
	close(release) // let the device verb land
	// The correlated result lands when the verb lands.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res := results.all()
		if len(res) == 1 && res[0].OK && res[0].Verb == "stop" {
			return // the drain proof
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no OK lifecycle result after the idle stop; results = %v", results.all())
}

// TestLifecycleVerbSingleFlightRefusesASecondInFlightVerb: a second lifecycle
// verb during an in-flight transition is refused lifecycle_busy (never queued
// behind it, never a second device call) — the same discipline as the wake
// seam's ErrWakeBusy.
func TestLifecycleVerbSingleFlightRefusesASecondInFlightVerb(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{}
	var deviceCalls atomic.Int32
	states := &wakeStateRecorder{}
	results := &lifecycleResultRecorder{}
	opts := wakeOptions(states, make(chan wire.OfferAck, 4))
	opts.LifecycleResult = results.add
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "", phase: PhaseIdle}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	// The first verb: idle -> the device verb runs (single flight armed).
	a.step(st, lifecycleEvent{verb: "stop", run: func(context.Context) error {
		deviceCalls.Add(1)
		started <- struct{}{}
		<-release
		return nil
	}})
	waitSignal(t, "the first verb's device start", started)
	// The second verb while the first is in flight: refused lifecycle_busy,
	// zero additional device calls.
	a.step(st, lifecycleEvent{verb: "stop", run: func(context.Context) error {
		deviceCalls.Add(1)
		return nil
	}})
	if got := deviceCalls.Load(); got != 1 {
		t.Fatalf("device calls = %d, want exactly 1 (single flight — no second device call)", got)
	}
	res := results.all()
	var sawBusy bool
	for _, r := range res {
		if !r.OK && r.Reason == "lifecycle_busy" {
			sawBusy = true
		}
	}
	if !sawBusy {
		t.Fatalf("results = %v, want a lifecycle_busy refusal for the second in-flight verb", res)
	}
	close(release)
}

// TestLifecycleVerbDeliveryIsQueuedAndNonBlocking: LifecycleStop/LifecycleStart
// deliver through the actor's event queue (never blocking the caller) and the
// result is reported asynchronously. A stopped actor reports ErrStopped.
func TestLifecycleVerbDeliveryIsQueuedAndNonBlocking(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{}
	states := &wakeStateRecorder{}
	results := &lifecycleResultRecorder{}
	opts := wakeOptions(states, make(chan wire.OfferAck, 4))
	opts.LifecycleResult = results.add
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	// Deliver through the public seam (queued, never blocking).
	done := make(chan error, 1)
	go func() { done <- a.LifecycleStop(func(context.Context) error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("LifecycleStop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LifecycleStop blocked (delivery must be queued, never blocking)")
	}
	// The idle actor performs the transition; the result lands.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res := results.all()
		if len(res) == 1 && res[0].OK && res[0].Verb == "stop" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no OK lifecycle result after the queued stop; results = %v", results.all())
}
