package plane

// The policy-knob seam resolution (INV-config-11/15 -> INV-execution-16/18,
// D2): the named registry readers (INV-config-6) wired into the slot actors
// and idle runtimes. ONE documented meaning, asserted by the knobs' contract
// test (tests/contracts/execution/plane_knobs_test.go):
//
//   - a knob OPTION of 0 derives the registry reader's value VERBATIM: the
//     reader's absent-key documented default is applied once at the config
//     parse boundary (core/config), and a PRESENT 0 is the DISABLED
//     value read through unchanged — preemption off (INV-execution-18), the
//     conservative-only cancel path (D2), re-observe at the next tick
//     (INV-execution-16). It is never folded back into a default at this
//     seam (failures.md pattern 4: a consumer-side 0->default fold would
//     make "off" unexpressible);
//   - a NON-ZERO option overrides the config value explicitly (the
//     construction seam's set-flag shape: unset — 0 — means config rules);
//   - a negative option is a construction error, and a reader value outside
//     the validated range is a construction error naming the knob (fail
//     closed, never silently clamped — the load boundary validates the same
//     range; this is defense-in-depth for a hand-assembled registry).
//
// The DemandPreemption knob resolves through
// lifecycle.DemandPreemptionFrom (the same semantics; the device-b port's P5
// structural seam) at the Build call site; the two knobs here read the
// LANDED registry readers directly (the config packet landed them;
// core/config/queueknobs.go + executionknobs.go). Owner:
// core/execution/plane.

import (
	"fmt"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// maxCancelAbortBudgetSeconds is the validated range's upper bound of
// execution.cancel_abort_budget_seconds (INV-config-15: default 30, range
// 0..3600). The lower bound is 0 — where 0 is the DISABLED value, not a gap.
const maxCancelAbortBudgetSeconds = 3600

// SeamKnobs are one plane's resolved policy-knob seam values: exactly what
// Build wired into the slot actors and idle runtimes.
type SeamKnobs struct {
	// DemandPreemption is wired to lifecycle.NewIdleRuntime
	// (INV-execution-18's named-demand preemption bound; 0 = disabled).
	DemandPreemption time.Duration
	// CancelAbortBudget is wired to slot.Options.CancelAbortBudget (D2; 0 =
	// the abort acceptance is disabled — the conservative-only path).
	CancelAbortBudget time.Duration
}

// SeamKnobsForTest reports the exact knob values Build resolved and wired
// (the gateway/testseam.go precedent: external contract tests only). It
// reads construction state and changes nothing.
func (p *Plane) SeamKnobsForTest() SeamKnobs { return p.knobs }

// DrainSwitchTicksForTest waits for every in-flight switch tick to land
// (the tickSwitchAsync goroutines). The production tick is single-flight and
// non-blocking for the profile loop (operator 2026-12-10: a Device-A device wait
// must never stall the loop's other entries), so a synchronous test drives
// tickProfiles and THEN drains the ticks before asserting on the device calls
// (the gateway/testseam.go precedent: external contract tests only).
func (p *Plane) DrainSwitchTicksForTest() {
	for {
		p.tickMu.Lock()
		n := len(p.tickInFlight)
		p.tickMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// resolveCancelAbortBudget applies the knob resolution to the D2
// cooperative-cancel confirmation budget (the registry's one named reader is
// Registry.CancelAbortBudgetSeconds).
func resolveCancelAbortBudget(override time.Duration, reg *config.Registry) (time.Duration, error) {
	if override < 0 {
		return 0, &buildError{Field: "CancelAbortBudget", Msg: "must not be negative (0 = derived from the config source)"}
	}
	if override != 0 {
		return override, nil
	}
	secs := reg.CancelAbortBudgetSeconds()
	if secs < 0 || secs > maxCancelAbortBudgetSeconds {
		return 0, &buildError{Field: "CancelAbortBudget", Msg: fmt.Sprintf(
			"execution.cancel_abort_budget_seconds = %d is outside the validated range 0..%d (D2)",
			secs, maxCancelAbortBudgetSeconds)}
	}
	return time.Duration(secs) * time.Second, nil
}
