package lifecycle

// The cold-path notice's suppressed outcome (evidence honesty): a dropped
// wake (the actor's typed ErrWakeBusy — fire-and-forget demand suppressed at
// delivery, the caller's bounded retry re-drives it) renders
// `outcome=suppressed`, never `launch_failed` (there was no relaunch to
// fail). A real relaunch error keeps `outcome=launch_failed`.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
)

// coldNoticeFixture drives one not-idle refusal into the cold path with
// ALLOWING evidence and the given ColdLaunch outcome.
func coldNoticeFixture(t *testing.T, launchErr error) *wireFixture {
	t.Helper()
	busy := statusReady("model-chat", fxChat, 43008, true)
	script := make([]switchCall, 0, 2)
	for i := 0; i < 2; i++ {
		script = append(script, switchCall{response: wireOK(t, busy)})
	}
	fx := newWireFixture(t, 0, script...)
	fx.launchErr = launchErr
	fx.coldIn = ColdStartInput{
		FallbackDemand:       DemandRow{Unit: "u", JobID: "j1", LiveOwnerProof: "p", Eligible: true},
		RegisteredLocalCards: []string{"GPU-TEST"},
		LocalCards:           map[string]string{"GPU-TEST": "lease-1"},
	}
	t0 := fx.clock.Now()
	fx.idle.Observe(slot.ActivityNotice{
		JobID: "j", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: t0,
	})
	fx.clock.Advance(5 * time.Minute)
	if _, err := fx.wiring.Tick(context.Background(), "model-small"); err == nil {
		t.Fatal("the busy endpoint must refuse the switch into the cold path")
	}
	return fx
}

// coldLine returns the fixture's one cold_start notice line.
func coldLine(fx *wireFixture) string {
	for _, line := range fx.logged {
		if strings.HasPrefix(line, "cold_start ") {
			return line
		}
	}
	return ""
}

func TestColdPathLabelsASuppressedWake(t *testing.T) {
	t.Parallel()
	fx := coldNoticeFixture(t, slot.ErrWakeBusy)
	line := coldLine(fx)
	if line == "" || !strings.Contains(line, "outcome=suppressed") {
		t.Fatalf("a dropped wake must render outcome=suppressed, got %q (logged %v)", line, fx.logged)
	}
	if strings.Contains(line, "launch_failed") {
		t.Fatalf("a suppressed wake is not a relaunch failure: %q", line)
	}
}

func TestColdPathLabelsAFailedLaunch(t *testing.T) {
	t.Parallel()
	fx := coldNoticeFixture(t, errors.New("loader dial: boom"))
	line := coldLine(fx)
	if line == "" || !strings.Contains(line, "outcome=launch_failed") {
		t.Fatalf("a real launch failure must keep outcome=launch_failed, got %q (logged %v)", line, fx.logged)
	}
}
