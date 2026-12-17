package plane

// The switch-tick stall bound (operator 2026-12-10, the 2026-12-10 11:39
// incident's secondary): the Device-A switch's device wait (Control.Select,
// readyTimeout 300 s — installer/device-a/control.go) must never stall the profile
// loop's other entries. tickProfiles makes each profiled entry's switch tick
// SINGLE-FLIGHT and NON-BLOCKING: an entry whose Tick is in flight is skipped
// on the next tick; the loop keeps ticking the other entries.
//
// PRE-FIX FAILURE: the old sequential tickProfiles ran w.Tick inline — the
// blocked entry's 5 s wait stalled every other entry's tick for its whole
// duration (the assertion below sees the other entry tick once, not >= 2).

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/wire"
	"github.com/nextark/mg3-core/core/execution/device"
)

// tssBlockedChannel is the device control channel of the blocked entry: its
// first Status call blocks on the gate (the 300 s device wait's shape), every
// later call answers immediately.
type tssBlockedChannel struct {
	mu      sync.Mutex
	gate    chan struct{}
	calls   atomic.Int64
	release chan struct{}
}

func (c *tssBlockedChannel) Status(ctx context.Context) (device.Status, error) {
	if c.calls.Add(1) == 1 {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return device.Status{}, ctx.Err()
		}
	}
	return device.Status{State: "ready", Profile: "model-chat", PID: 7}, nil
}

func (c *tssBlockedChannel) Select(context.Context, string) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

func (c *tssBlockedChannel) Start(context.Context) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

func (c *tssBlockedChannel) Stop(context.Context) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

// tssCountingChannel is the device control channel of the OTHER entry: it
// counts every Status call (the tick's first device call) so the test can
// prove the loop kept ticking it while the first entry was blocked.
type tssCountingChannel struct {
	calls atomic.Int64
}

func (c *tssCountingChannel) Status(context.Context) (device.Status, error) {
	c.calls.Add(1)
	return device.Status{State: "ready", Profile: "model-chat", PID: 7}, nil
}

func (c *tssCountingChannel) Select(context.Context, string) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

func (c *tssCountingChannel) Start(context.Context) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

func (c *tssCountingChannel) Stop(context.Context) (device.TransitionResult, error) {
	return device.TransitionResult{}, nil
}

// tssWiring builds one entry's switch wiring over the given control channel
// and returns it with the SAME idle runtime the wiring drives (the caller
// stands the demand on it — Decide then fires a switch target on the first
// tick and the transaction reaches the device).
func tssWiring(t *testing.T, entry string, ctl lifecycle.DeviceControl) (*lifecycle.SwitchWiring, *lifecycle.IdleRuntime) {
	t.Helper()
	latch := lifecycle.NewSwitchLatch(time.Minute)
	rt, err := lifecycle.NewIdleRuntime(
		lifecycle.ProfilePolicy{Anchor: "model-chat", IdleGrace: time.Hour},
		time.Second, time.Now, func(string) {})
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}
	sw, err := lifecycle.NewSwitcher(lifecycle.SwitcherOptions{
		Entry: entry, Owner: lifecycle.ActorIdentity(entry),
		Registered: map[string]lifecycle.SwitchTarget{
			"model-chat":      {Model: "/var/lib/mg3/models/model-chat.gguf", ContextTokens: 43008},
			"model-small": {Model: "/var/lib/mg3/models/model-small.gguf", ContextTokens: 65536},
		},
		Control: ctl, Latch: latch, Now: time.Now,
		Report: func(string, string) {}, Log: func(string) {},
	})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}
	w, err := lifecycle.NewSwitchWiring(lifecycle.SwitchWiringOptions{
		Entry: entry, Owner: lifecycle.ActorIdentity(entry),
		Idle: rt, Switcher: sw, Latch: latch,
		Running:      func() string { return "" },
		Claims:       func() []string { return nil },
		ColdEvidence: func() lifecycle.ColdStartInput { return lifecycle.ColdStartInput{} },
		ColdLaunch:   func(string) error { return nil },
		Recoverer:    lifecycle.NewRecoverer(func(string) error { return nil }, func(string) error { return nil }),
		Now:          time.Now,
		Log:          func(string) {},
	})
	if err != nil {
		t.Fatalf("NewSwitchWiring: %v", err)
	}
	return w, rt
}

// TestTickProfilesSingleFlightSwitchTickDoesNotStallTheLoop: the blocked
// entry's first Tick holds the device for 5 s (the 300 s wait's shape); with
// ProfileInterval 200 ms the OTHER entry's tick must fire >= 2 times while
// the first is blocked, and the blocked entry itself must not be re-driven
// while its attempt is in flight (single-flight). PRE-FIX FAILURE: the old
// sequential tickProfiles blocked the whole loop on the first entry's Tick —
// the other entry ticked once, not >= 2.
func TestTickProfilesSingleFlightSwitchTickDoesNotStallTheLoop(t *testing.T) {
	blocked := &tssBlockedChannel{gate: make(chan struct{}), release: make(chan struct{})}
	counting := &tssCountingChannel{}

	p := &Plane{
		profile:         newProfileTracker(),
		idle:            map[string]*lifecycle.IdleRuntime{},
		idleEval:        map[string]bool{},
		switches:        map[string]*lifecycle.SwitchWiring{},
		tickInFlight:    map[string]bool{},
		profileInterval: 200 * time.Millisecond,
	}
	// Both entries carry a standing demand naming the non-anchor profile:
	// Decide fires a switch target on the first tick, reaching the device.
	entries := []struct {
		entry string
		w     *lifecycle.SwitchWiring
		rt    *lifecycle.IdleRuntime
	}{}
	for _, e := range []struct {
		name string
		ctl  lifecycle.DeviceControl
	}{
		{"remote-a", blocked},
		{"remote-b", counting},
	} {
		w, rt := tssWiring(t, e.name, e.ctl)
		entries = append(entries, struct {
			entry string
			w     *lifecycle.SwitchWiring
			rt    *lifecycle.IdleRuntime
		}{e.name, w, rt})
	}
	for _, e := range entries {
		p.idle[e.entry] = e.rt
		p.idleEval[e.entry] = true
		p.switches[e.entry] = e.w
		profile := "model-small"
		e.rt.Demand(wire.ProfileDemand{
			DemandID: "pd-" + e.entry, Entry: e.entry, Profile: &profile,
			Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_100,
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The standing demands must reach the preemption window (1 s) before
	// Decide fires a switch target — the same wait the production tests make.
	time.Sleep(1100 * time.Millisecond)
	// The loop's shape: tickProfiles on the 200 ms cadence (profileLoop's
	// tick half; the deferred boot path is not part of this test).
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(p.profileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.tickProfiles(ctx)
			}
		}
	}()

	// While remote-a's first Tick is blocked in the device wait, remote-b's
	// tick must keep firing: >= 2 Status calls within ~1 s (5 ticks at
	// 200 ms; the old sequential code stalls the loop for the whole 5 s).
	deadline := time.Now().Add(1200 * time.Millisecond)
	for time.Now().Before(deadline) && counting.calls.Load() < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := counting.calls.Load(); n < 2 {
		t.Fatalf("remote-b ticked %d× while remote-a was blocked — the loop stalled (want >= 2)", n)
	}
	// Single-flight: remote-a's in-flight attempt is not re-driven — exactly
	// one Status call from the blocked channel while it is blocked.
	if n := blocked.calls.Load(); n != 1 {
		t.Fatalf("remote-a drove %d device calls while blocked — the tick must be single-flight (want 1)", n)
	}
	// Release the block and let the loop drain; then prove the in-flight flag
	// cleared (the next tick may drive remote-a again).
	close(blocked.gate)
	waitFor2(t, "the blocked tick to land", func() bool {
		p.tickMu.Lock()
		n := p.tickInFlight["remote-a"]
		p.tickMu.Unlock()
		return !n
	})
	cancel()
	<-done
}

// waitFor2 is waitFor with a 5 s bound (the plane package has no shared wait
// helper; the contracts suite's waitFor lives in tests/contracts).
func waitFor2(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}
