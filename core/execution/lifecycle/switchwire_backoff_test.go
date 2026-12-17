package lifecycle

// The precondition-refusal backoff (G4, acceptance (b)): the measured hot
// loop — the actor re-drove switch_not_idle / cold_start_denied every ~2s
// (3,740 + 3,296 refusals in one morning). A refused precondition cycle now
// paces its re-attempt through a bounded exponential backoff (base 250ms,
// cap 5s — the study's rec. row 16: "back off like OfferBusy (bounded
// backoff, cap 5 s)"): the actor's hot tick never re-drives the device while
// the window stands, and the window doubles to the cap between attempts.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
)

// TestPreconditionRefusalsBackOff pins the cadence: an immediate re-tick
// makes no device attempt (the hot loop is gone), the window doubles to the
// 5s cap between attempts, and the cold gate adjudicates inside the paced
// cycle (the measured switch_not_idle + cold_start_denied pair).
func TestPreconditionRefusalsBackOff(t *testing.T) {
	// The endpoint is busy and then unobservable: every attempt refuses
	// switch_not_idle; the zero cold evidence denies cold_start_denied.
	busy := statusReady("model-chat", fxChat, 43008, true)
	script := make([]switchCall, 0, 8)
	for i := 0; i < 8; i++ {
		script = append(script, switchCall{response: wireOK(t, busy)})
	}
	fx := newWireFixture(t, 0, script...)

	// Fire the decision at every tick (past the idle grace).
	t0 := fx.clock.Now()
	fx.idle.Observe(slot.ActivityNotice{
		JobID: "j", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: t0,
	})
	fx.clock.Advance(5 * time.Minute)

	// Attempt 1: the switch refuses and the cold gate adjudicates the pair.
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatalf("the busy endpoint must refuse the switch")
	}
	attempts := len(fx.channel.lines)
	if attempts != 1 {
		t.Fatalf("device attempts = %d, want 1", attempts)
	}
	sawCold := false
	for _, line := range fx.logged {
		if strings.Contains(line, "cold_start_denied") {
			sawCold = true
		}
	}
	if !sawCold {
		t.Fatalf("the cold gate must adjudicate the not-idle refusal (cold_start_denied), logged %v", fx.logged)
	}

	// The hot-loop break: an immediate re-tick (the actor's ~2s cadence)
	// makes NO new device attempt while the window stands.
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatalf("the paced re-tick must still answer the refusal")
	}
	if got := len(fx.channel.lines); got != attempts {
		t.Fatalf("the actor's hot tick re-drove the device: attempts %d -> %d", attempts, got)
	}

	// The window doubles between attempts and caps at 5s: each step waits
	// out exactly the current window (250ms, 500ms, 1s, 2s, 4s, then the 5s
	// cap).
	window := preconditionBackoffBase
	for step := 0; step < 6; step++ {
		fx.clock.Advance(window - time.Millisecond)
		if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
			t.Fatalf("step %d: the busy endpoint must still refuse", step)
		}
		if got := len(fx.channel.lines); got != attempts {
			t.Fatalf("step %d: attempt fired %v early (window %v)", step, got-attempts, window)
		}
		fx.clock.Advance(time.Millisecond)
		if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
			t.Fatalf("step %d: the busy endpoint must still refuse", step)
		}
		attempts++
		if got := len(fx.channel.lines); got != attempts {
			t.Fatalf("step %d: the attempt did not fire at the window edge", step)
		}
		if window < preconditionBackoffCap {
			window *= 2
		}
		if window > preconditionBackoffCap {
			window = preconditionBackoffCap
		}
	}
	// The cap holds: a 4s re-tick after the last attempt is skipped (the
	// steady state is one attempt per 5s, never the 2s hot loop).
	fx.clock.Advance(4 * time.Second)
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatalf("the busy endpoint must still refuse")
	}
	if got := len(fx.channel.lines); got != attempts {
		t.Fatalf("the 5s cap did not hold: an attempt fired at +4s (attempts %d -> %d)", attempts, got)
	}
	fx.clock.Advance(time.Second)
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatalf("the busy endpoint must still refuse")
	}
	if got := len(fx.channel.lines); got != attempts+1 {
		t.Fatalf("the attempt did not fire at the 5s cap edge")
	}
}
