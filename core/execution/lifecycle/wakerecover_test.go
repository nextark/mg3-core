package lifecycle

// The wake-recover executor's behavior (INV-execution-10's demand path):
// single-flight (never two concurrent relaunches), the attempt cooldown's
// suppression, the typed evidence line's exact shape and Start's error
// propagation. The fake control channel is local and synthetic.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/device"
)

// fakeWakeControl is a synthetic DeviceControl: Start records its calls,
// returns the configured error and optionally blocks until release.
type fakeWakeControl struct {
	startErr error
	block    chan struct{} // when non-nil, Start blocks until closed
	started  chan struct{} // signalled at each Start entry (buffered)

	mu    sync.Mutex
	calls int
}

func (f *fakeWakeControl) Status(context.Context) (device.Status, error) {
	return device.Status{}, errors.New("unused")
}

func (f *fakeWakeControl) Select(context.Context, string) (device.TransitionResult, error) {
	return device.TransitionResult{}, errors.New("unused")
}

func (f *fakeWakeControl) Stop(context.Context) (device.TransitionResult, error) {
	return device.TransitionResult{}, errors.New("unused")
}

func (f *fakeWakeControl) Start(ctx context.Context) (device.TransitionResult, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return device.TransitionResult{}, ctx.Err()
		}
	}
	return device.TransitionResult{}, f.startErr
}

func (f *fakeWakeControl) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// wakeDenied is the typed launch-denial shape (installer/device-a's StartDenied).
type wakeDenied struct{ code string }

func (d *wakeDenied) Error() string            { return "denied: " + d.code }
func (d *wakeDenied) LaunchDenialCode() string { return d.code }

// lineLog collects the emitted evidence lines.
type lineLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *lineLog) log(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
}

func (l *lineLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// TestWakeRecoverSingleFlightSuppressesAConcurrentCall: while one attempt
// runs, a concurrent second call is suppressed immediately (typed busy,
// exactly one ctl.Start ever) and its evidence names in_flight.
func TestWakeRecoverSingleFlightSuppressesAConcurrentCall(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	ctl := &fakeWakeControl{block: release, started: make(chan struct{}, 1)}
	lg := &lineLog{}
	rec := NewWakeRecover(ctl, time.Hour, lg.log)

	firstDone := make(chan error, 1)
	go func() { firstDone <- rec(context.Background()) }()
	<-ctl.started // the attempt is in flight

	secondErr := rec(context.Background())
	if !errors.Is(secondErr, ErrWakeRecoverBusy) {
		t.Fatalf("second call = %v, want ErrWakeRecoverBusy", secondErr)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first call = %v, want nil", err)
	}
	if got := ctl.count(); got != 1 {
		t.Fatalf("ctl.Start calls = %d, want exactly 1 (single flight)", got)
	}
	lines := lg.snapshot()
	if len(lines) != 2 {
		t.Fatalf("evidence lines = %v, want one suppressed + one recovered", lines)
	}
	if want := `wake_recover outcome=suppressed code=in_flight detail=`; !strings.HasPrefix(lines[0], want) {
		t.Errorf("suppressed line = %q, want prefix %q", lines[0], want)
	}
	if lines[1] != `wake_recover outcome=recovered code= detail=""` {
		t.Errorf("recovered line = %q, want the exact recovered shape", lines[1])
	}
}

// TestWakeRecoverAttemptCooldownSuppresses: a wake inside the attempt
// cooldown (anchored at the last attempt's start/failure) is suppressed with
// evidence and launches nothing; after the window a new attempt runs.
func TestWakeRecoverAttemptCooldownSuppresses(t *testing.T) {
	t.Parallel()
	ctl := &fakeWakeControl{}
	lg := &lineLog{}
	rec := NewWakeRecover(ctl, 40*time.Millisecond, lg.log)

	if err := rec(context.Background()); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	err := rec(context.Background()) // inside the cooldown
	if !errors.Is(err, ErrWakeRecoverCooling) {
		t.Fatalf("call inside cooldown = %v, want ErrWakeRecoverCooling", err)
	}
	if got := ctl.count(); got != 1 {
		t.Fatalf("ctl.Start calls = %d, want 1 (the cooldown launch is paced)", got)
	}
	lines := lg.snapshot()
	if want := `wake_recover outcome=suppressed code=cooldown detail=`; !strings.HasPrefix(lines[len(lines)-1], want) {
		t.Errorf("cooldown line = %q, want prefix %q", lines[len(lines)-1], want)
	}
	time.Sleep(80 * time.Millisecond) // past the cooldown window
	if err := rec(context.Background()); err != nil {
		t.Fatalf("attempt after the cooldown: %v", err)
	}
	if got := ctl.count(); got != 2 {
		t.Fatalf("ctl.Start calls = %d, want 2 (the window lapsed)", got)
	}
}

// TestWakeRecoverEvidenceAndErrorPropagation: every call renders exactly one
// line of the pinned shape; a typed LaunchDenial is outcome=denied with the
// pack's own code echoed, any other Start error is outcome=failed, and both
// propagate UNCHANGED to the caller.
func TestWakeRecoverEvidenceAndErrorPropagation(t *testing.T) {
	t.Parallel()
	denial := &wakeDenied{code: "pending_quit"}
	failure := errors.New("loader dial: boom")

	t.Run("denied echoes the pack's code", func(t *testing.T) {
		t.Parallel()
		ctl := &fakeWakeControl{startErr: denial}
		lg := &lineLog{}
		rec := NewWakeRecover(ctl, time.Hour, lg.log)
		err := rec(context.Background())
		if !errors.Is(err, denial) {
			t.Fatalf("err = %v, want the denial propagated unchanged", err)
		}
		want := `wake_recover outcome=denied code=pending_quit detail="denied: pending_quit"`
		if got := lg.snapshot(); len(got) != 1 || got[0] != want {
			t.Fatalf("evidence = %v, want [%s]", got, want)
		}
	})

	t.Run("an untyped failure is failed and propagates", func(t *testing.T) {
		t.Parallel()
		ctl := &fakeWakeControl{startErr: failure}
		lg := &lineLog{}
		rec := NewWakeRecover(ctl, time.Hour, lg.log)
		err := rec(context.Background())
		if !errors.Is(err, failure) {
			t.Fatalf("err = %v, want the Start error propagated unchanged", err)
		}
		want := `wake_recover outcome=failed code=start_error detail="loader dial: boom"`
		if got := lg.snapshot(); len(got) != 1 || got[0] != want {
			t.Fatalf("evidence = %v, want [%s]", got, want)
		}
	})

	t.Run("recovered carries the exact empty-code shape", func(t *testing.T) {
		t.Parallel()
		ctl := &fakeWakeControl{}
		lg := &lineLog{}
		rec := NewWakeRecover(ctl, time.Hour, lg.log)
		if err := rec(context.Background()); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		want := `wake_recover outcome=recovered code= detail=""`
		if got := lg.snapshot(); len(got) != 1 || got[0] != want {
			t.Fatalf("evidence = %v, want [%s]", got, want)
		}
	})
}
