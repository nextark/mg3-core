package slot

// The wake/recover seam's actor behavior (INV-execution-10): the recover is
// spawned ONLY on a failed probe at the wait boundary (never for a running or
// quiescing slot, never on a local card, never on a ready probe), the actor
// goroutine never blocks on it (offers keep flowing), the completion
// re-probes at the wait boundary, and Wake's delivery is non-blocking
// fire-and-forget demand (ErrWakeBusy) while offers keep the blocking send
// (INV-execution-1).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// wakeTestClient is a synthetic remote ExecutionClient: readiness is a flag
// and every probe is counted.
type wakeTestClient struct {
	ready  atomic.Bool
	probes atomic.Int32
}

func (c *wakeTestClient) Key() string  { return "remote-t" }
func (c *wakeTestClient) Card() string { return "" }
func (c *wakeTestClient) Readiness(context.Context) bool {
	c.probes.Add(1)
	return c.ready.Load()
}

func (c *wakeTestClient) Complete(context.Context, string, json.RawMessage, string) (ClientResult, error) {
	return ClientResult{Payload: json.RawMessage(`{"ok":true}`)}, nil
}

func (c *wakeTestClient) Release() (DrainProof, error) { return DrainProof{Proven: true}, nil }

// wakeTestSelector answers the client's own runtime key.
type wakeTestSelector struct{}

func (wakeTestSelector) Select(string, string) (string, bool) { return "remote-t", true }

// wakeTestLease is the non-nil local-card lease (the inert-wake case).
type wakeTestLease struct{}

func (wakeTestLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	return LeaseOutcome{Outcome: wire.OfferOutcomeBusy}, nil
}

func (wakeTestLease) Renew(string) Renewal { return Renewal{Held: true} }
func (wakeTestLease) Release(string) error { return nil }

// wakeStateRecorder captures the emitted state JSON.
type wakeStateRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *wakeStateRecorder) out(js string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, js)
}

func (r *wakeStateRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// wakeOptions fills every required seam; tests override Recover/WakeAuth.
func wakeOptions(states *wakeStateRecorder, acks chan wire.OfferAck) Options {
	return Options{
		Heartbeat:  10 * time.Millisecond,
		Now:        time.Now,
		Log:        func(DeadlineNotice) {},
		Activity:   func(ActivityNotice) {},
		AbortLog:   func(AbortNotice) {},
		OfferAck:   func(a wire.OfferAck) { acks <- a },
		CancelAck:  func(wire.CancelAck) {},
		StateOut:   states.out,
		Select:     wakeTestSelector{},
		Quiescence: func(string) (QuiescenceProof, error) { return QuiescenceProof{}, errors.New("unused") },
		Completing: func(string, CompletionSignal) error { return nil },
		Failing:    func(string, string, string, string) error { return nil },
	}
}

// waitSignal drains ch within the bound (a positive-arrival assertion).
func waitSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// assertSilent asserts ch stays silent for the settle window (a negative).
func assertSilent(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s must not happen", what)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestStepWakeSpawnsRecoverOnlyOnAFailedProbeAtTheWaitBoundary pins the
// spawn conditions exactly: a failed probe at the wait boundary spawns ONE
// attempt (single flight), a ready probe never spawns, a running/quiescing
// slot is never even probed ("a wake never disturbs a running or quiescing
// slot"), a local slot is inert, and nil Recover stays probe-only.
func TestStepWakeSpawnsRecoverOnlyOnAFailedProbeAtTheWaitBoundary(t *testing.T) {
	t.Parallel()

	t.Run("failed probe spawns one recover (single flight)", func(t *testing.T) {
		t.Parallel()
		cl := &wakeTestClient{} // not ready
		var calls atomic.Int32
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		states := &wakeStateRecorder{}
		opts := wakeOptions(states, make(chan wire.OfferAck, 4))
		opts.WakeAuth = "tok"
		opts.Recover = func(ctx context.Context) error {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return nil
		}
		a, err := New("s", "", cl, opts)
		if err != nil {
			t.Fatal(err)
		}
		st := &state{card: "", phase: PhaseIdle}
		a.step(st, wakeEvent{})
		waitSignal(t, "the recover spawn", started)
		if st.phase != PhaseAcquiring {
			t.Fatalf("phase = %s, want acquiring (the existing wake phase rule)", st.phase)
		}
		a.step(st, wakeEvent{}) // a second wake during the attempt
		assertSilent(t, "a second recover spawn", started)
		if got := calls.Load(); got != 1 {
			t.Fatalf("recover calls = %d, want exactly 1 (single flight)", got)
		}
		close(release)
	})

	t.Run("a ready probe never spawns", func(t *testing.T) {
		t.Parallel()
		cl := &wakeTestClient{}
		cl.ready.Store(true)
		called := make(chan struct{}, 1)
		states := &wakeStateRecorder{}
		opts := wakeOptions(states, make(chan wire.OfferAck, 4))
		opts.Recover = func(context.Context) error { called <- struct{}{}; return nil }
		a, err := New("s", "", cl, opts)
		if err != nil {
			t.Fatal(err)
		}
		st := &state{card: "", phase: PhaseIdle}
		a.step(st, wakeEvent{})
		assertSilent(t, "a recover spawn on a ready probe", called)
		if got := cl.probes.Load(); got != 1 {
			t.Fatalf("probes = %d, want exactly 1", got)
		}
		if st.phase != PhaseIdle {
			t.Fatalf("phase = %s, want idle", st.phase)
		}
	})

	t.Run("a running or quiescing slot is never probed nor recovered", func(t *testing.T) {
		t.Parallel()
		for _, phase := range []Phase{PhaseRunning, PhaseQuiescing} {
			cl := &wakeTestClient{}
			called := make(chan struct{}, 1)
			states := &wakeStateRecorder{}
			opts := wakeOptions(states, make(chan wire.OfferAck, 4))
			opts.Recover = func(context.Context) error { called <- struct{}{}; return nil }
			a, err := New("s", "", cl, opts)
			if err != nil {
				t.Fatal(err)
			}
			st := &state{card: "", phase: phase, runningJobID: "j1"}
			a.step(st, wakeEvent{})
			assertSilent(t, "a recover spawn while "+string(phase), called)
			if got := cl.probes.Load(); got != 0 {
				t.Fatalf("phase %s: probes = %d, want 0 (a wake never disturbs a running or quiescing slot)", phase, got)
			}
			if st.phase != phase {
				t.Fatalf("phase = %s, want %s untouched", st.phase, phase)
			}
		}
	})

	t.Run("a local slot is inert to a wake", func(t *testing.T) {
		t.Parallel()
		cl := &wakeTestClient{}
		called := make(chan struct{}, 1)
		states := &wakeStateRecorder{}
		opts := wakeOptions(states, make(chan wire.OfferAck, 4))
		opts.Lease = wakeTestLease{}
		opts.Recover = func(context.Context) error { called <- struct{}{}; return nil }
		a, err := New("s", "GPU-x", cl, opts)
		if err != nil {
			t.Fatal(err)
		}
		st := &state{card: "GPU-x", phase: PhaseIdle}
		a.step(st, wakeEvent{})
		assertSilent(t, "a recover spawn on a local slot", called)
		if got := cl.probes.Load(); got != 0 {
			t.Fatalf("local slot probes = %d, want 0 (a local slot is inert to a wake)", got)
		}
	})

	t.Run("nil Recover stays probe-only", func(t *testing.T) {
		t.Parallel()
		cl := &wakeTestClient{} // not ready
		states := &wakeStateRecorder{}
		opts := wakeOptions(states, make(chan wire.OfferAck, 4))
		a, err := New("s", "", cl, opts)
		if err != nil {
			t.Fatal(err)
		}
		st := &state{card: "", phase: PhaseIdle}
		a.step(st, wakeEvent{}) // must not panic and must not spawn
		if got := cl.probes.Load(); got != 1 {
			t.Fatalf("probes = %d, want 1", got)
		}
		if st.phase != PhaseAcquiring {
			t.Fatalf("phase = %s, want acquiring (recovery pending)", st.phase)
		}
	})
}

// TestStepWakeDoesNotBlockOnASlowRecover: the actor goroutine never blocks on
// the relaunch seam — while a recover attempt hangs, a dispatched offer is
// still answered promptly (offers keep flowing).
func TestStepWakeDoesNotBlockOnASlowRecover(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{} // not ready
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	acks := make(chan wire.OfferAck, 8)
	states := &wakeStateRecorder{}
	opts := wakeOptions(states, acks)
	opts.WakeAuth = "tok"
	opts.Recover = func(ctx context.Context) error {
		started <- struct{}{}
		<-release // the device relaunch hangs
		return nil
	}
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	if err := a.Wake("tok"); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	waitSignal(t, "the recover start", started)

	if err := a.Offer(wire.Dispatched{JobID: "j1", Persona: "p"}); err != nil {
		t.Fatalf("Offer during a slow recover: %v", err)
	}
	select {
	case ack := <-acks:
		if ack.JobID != "j1" || ack.Outcome != wire.OfferOutcomeBusy {
			t.Fatalf("ack = %+v, want busy for j1 (the probe reads not-ready)", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the actor goroutine stalled behind the slow recover (offers must keep flowing)")
	}
	close(release)
}

// TestWakeDuringInFlightRecoverIsDroppedAndCounted: while a recover attempt
// runs, a second wake is dropped at delivery with the typed ErrWakeBusy —
// the router counts it and the caller's poll re-drives it; it is never queued
// behind the attempt and never spawns a second relaunch.
func TestWakeDuringInFlightRecoverIsDroppedAndCounted(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{} // not ready
	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	states := &wakeStateRecorder{}
	opts := wakeOptions(states, make(chan wire.OfferAck, 4))
	opts.WakeAuth = "tok"
	opts.Recover = func(ctx context.Context) error {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return nil
	}
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	if err := a.Wake("tok"); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	waitSignal(t, "the recover start", started)

	if err := a.Wake("tok"); !errors.Is(err, ErrWakeBusy) {
		t.Fatalf("Wake during an in-flight recover = %v, want ErrWakeBusy (dropped and counted, never queued)", err)
	}
	close(release)
	// The attempt ends; demand re-arms — with the endpoint now up the wake
	// probes ready and spawns nothing further.
	cl.ready.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := a.Wake("tok"); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // settle: the storm never double-spawns
	if got := calls.Load(); got != 1 {
		t.Fatalf("recover calls = %d, want exactly 1", got)
	}
}

// TestWakeDeliveryIsNonBlockingDemand: a full events queue drops the wake
// with typed ErrWakeBusy (the router counts it) instead of blocking the
// caller's 2s poll — while a normal offer send still blocks and queues
// (INV-execution-1).
func TestWakeDeliveryIsNonBlockingDemand(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{}
	states := &wakeStateRecorder{}
	acks := make(chan wire.OfferAck, 4)
	opts := wakeOptions(states, acks)
	opts.WakeAuth = "tok"
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ { // fill the buffered queue (no actor loop drains it)
		a.events <- wakeEvent{}
	}

	done := make(chan error, 1)
	go func() { done <- a.Wake("tok") }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrWakeBusy) {
			t.Fatalf("Wake on a full queue = %v, want ErrWakeBusy", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wake blocked on a full events queue (demand delivery must be non-blocking)")
	}

	<-a.events // free one slot
	if err := a.Wake("tok"); err != nil {
		t.Fatalf("Wake with room = %v, want delivered", err)
	}

	offerDone := make(chan error, 1)
	go func() { offerDone <- a.Offer(wire.Dispatched{JobID: "j1", Persona: "p"}) }()
	select {
	case err := <-offerDone:
		t.Fatalf("an offer must wait for queue room (INV-execution-1), returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	<-a.events // free one slot
	select {
	case err := <-offerDone:
		if err != nil {
			t.Fatalf("Offer after the queue freed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the queued offer did not complete after room freed")
	}
}

// TestRecoverCompletionReProbesAtTheWaitBoundary: when the attempt ends, the
// actor does one bounded readiness re-probe and applies the existing phase
// rules — a now-ready endpoint closes the pending acquire (acquiring ->
// idle).
func TestRecoverCompletionReProbesAtTheWaitBoundary(t *testing.T) {
	t.Parallel()
	cl := &wakeTestClient{} // not ready at the wake
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	states := &wakeStateRecorder{}
	opts := wakeOptions(states, make(chan wire.OfferAck, 4))
	opts.WakeAuth = "tok"
	opts.Recover = func(ctx context.Context) error {
		started <- struct{}{}
		<-release
		return nil
	}
	a, err := New("s", "", cl, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	if err := a.Wake("tok"); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	waitSignal(t, "the recover start", started)

	cl.ready.Store(true) // the relaunch brought the endpoint up
	close(release)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lines := states.all()
		for i, l := range lines {
			if strings.Contains(l, `"phase":"acquiring"`) {
				for _, later := range lines[i:] {
					if strings.Contains(later, `"phase":"idle"`) {
						return // the completion re-probe closed the acquire
					}
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no acquiring -> idle transition after the recover completion; states = %v", states.all())
}
