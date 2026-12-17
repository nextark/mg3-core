package lifecycle

// Rule-level table for the demand-driven switch decision (the ported
// _remote_profile_policy.py `choose_profile` scheduling half — target = the
// standing unmet named demand, the 75s bounded preemption, the idle grace on
// every switch, the idle return to the anchor): the pure ProfilePolicy.Switch
// rule, named divergences from the mg3 source documented at the function.
// The wiring half (IdleRuntime) and its preemption evidence are covered at the
// contract level (tests/contracts/execution) and in idleruntime_test.go.

import (
	"testing"
	"time"
)

// TestSwitchPreemptsWhenTheQueueSaysDue: a demand row the queue marks
// `preempt` (docs/QUEUE_PLAN.md A.2-11: a stronger aged band than the loaded
// profile's queued work, or a foreign job past its band's window) is the
// target at once — before the idle grace and the demand_preemption_seconds
// delay — and reports a preemption. Without the mark the same observation
// keeps the existing rules; a demand naming the loaded profile is never a
// switch.
func TestSwitchPreemptsWhenTheQueueSaysDue(t *testing.T) {
	t.Parallel()
	policy := ProfilePolicy{Anchor: "model-o-chat", IdleGrace: 300 * time.Second}
	const delay = 75 * time.Second
	if got, pre := policy.Switch("coding", 0, false, "model-small", true, 0, delay); got != "model-small" || !pre {
		t.Fatalf("Switch with the queue's preempt = (%q, %v), want (model-small, true) at once", got, pre)
	}
	if got, pre := policy.Switch("coding", 0, false, "model-small", false, 0, delay); got != "" || pre {
		t.Fatalf("Switch without it = (%q, %v), want stay (the grace and the delay decide)", got, pre)
	}
	if got, pre := policy.Switch("coding", 0, false, "coding", true, 0, delay); got != "" || pre {
		t.Fatalf("Switch for the loaded profile = (%q, %v), want stay", got, pre)
	}
}

func TestProfileSwitchRuleTable(t *testing.T) {
	const (
		grace  = 300 * time.Second
		preemp = 75 * time.Second
	)
	policy := ProfilePolicy{Anchor: "model-o-chat", IdleGrace: grace}
	cases := []struct {
		name       string
		loaded     string
		idleFor    time.Duration
		busy       bool
		demanded   string
		unmetFor   time.Duration
		preempt    time.Duration
		wantTarget string
	}{
		{"no demand on the anchor stays", "model-o-chat", time.Hour, false, "", 0, preemp, ""},
		{"no demand off-anchor before the grace stays", "coding", grace - time.Second, false, "", 0, preemp, ""},
		{"no demand off-anchor returns to the anchor at the grace", "coding", grace, false, "", 0, preemp, "model-o-chat"},
		{"a live generation blocks the idle return", "coding", time.Hour, true, "", 0, preemp, ""},
		{"a satisfied named demand is no pressure (byte-identical idle return)", "coding", time.Hour, false, "coding", 0, preemp, "model-o-chat"},
		{"unmet demand below the delay before the grace stays", "coding", 74 * time.Second, false, "model-small", 74 * time.Second, preemp, ""},
		{"unmet demand below the delay fires at grace expiry (demand outranks the anchor)", "coding", grace, false, "model-small", grace, preemp, "model-small"},
		{"unmet demand preempts the grace at the bounded delay", "coding", 75 * time.Second, false, "model-small", 75 * time.Second, preemp, "model-small"},
		{"preemption disabled waits out the grace", "coding", 100 * time.Second, false, "model-small", 100 * time.Second, 0, ""},
		{"preemption disabled still switches at grace expiry", "coding", grace, false, "model-small", grace, 0, "model-small"},
		{"busy keeps the backend put under unmet demand", "coding", time.Hour, true, "model-small", time.Hour, preemp, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := policy.Switch(tc.loaded, tc.idleFor, tc.busy, tc.demanded, false, tc.unmetFor, tc.preempt)
			if got != tc.wantTarget {
				t.Errorf("Switch = %q, want %q", got, tc.wantTarget)
			}
			// INV-execution-18's byte-identity clause: with NO unmet named
			// demand the decision is exactly the pure INV-execution-12 rule 4.
			if tc.demanded == "" || tc.demanded == tc.loaded {
				want := policy.IdleReturn(tc.loaded, tc.idleFor, tc.busy)
				if got != want {
					t.Errorf("no-demand decision %q differs from IdleReturn %q", got, want)
				}
			}
		})
	}
}
