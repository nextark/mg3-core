package lifecycle

// The demand runtime's target selection: the operator's explicit selection
// (Queue.SelectProfile's `operator-selection` source) is HIGHEST INTENT — it
// outranks every queue demand regardless of priority band — while queue rows
// keep the admitted priority order (INV-queue-3/4) and the longest continuous
// unmet wait breaks ties. Demand rows stay demand data: they steer the target
// and mint nothing else.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

func queueDemandRow(id, profile string, priority int) wire.ProfileDemand {
	p := profile
	return wire.ProfileDemand{
		DemandID: id, Entry: "remote-device-b", Profile: &p,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true,
		At: 1_730_000_100, Priority: priority,
	}
}

func operatorDemandRow(id, profile string) wire.ProfileDemand {
	p := profile
	return wire.ProfileDemand{
		DemandID: id, Entry: "remote-device-b", Profile: &p,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true,
		At: 1_730_000_100,
	}
}

func TestOperatorSelectionOutranksQueueDemand(t *testing.T) {
	clock := &switchClock{now: time.Unix(1_730_000_000, 0)}
	rt, err := NewIdleRuntime(
		ProfilePolicy{Anchor: "model-chat", IdleGrace: 300 * time.Second},
		DefaultDemandPreemption, clock.Now, func(string) {})
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}

	// A priority-5 queue demand for model-small and the operator's selection of
	// agentcpm both stand unmet.
	rt.Demand(queueDemandRow("d1", "model-small", 5))
	rt.Demand(operatorDemandRow("d2", "agentcpm"))
	clock.Advance(75 * time.Second)

	// The operator's choice is the target even though the queue row carries
	// the higher priority band (operator selection is highest intent).
	if got := rt.Decide("model-chat"); got != "agentcpm" {
		t.Errorf("decision with operator + queue demand = %q, want the operator's %q", got, "agentcpm")
	}

	// Releasing the operator's selection falls back to the queue's demand.
	rt.Demand(wire.ProfileDemand{
		DemandID: "d2", Entry: "remote-device-b", Profile: nil,
		Source: wire.ProfileDemandSourceOperator, DemandOnly: true, At: 1_730_000_200,
	})
	clock.Advance(75 * time.Second)
	if got := rt.Decide("model-chat"); got != "model-small" {
		t.Errorf("decision after the operator release = %q, want the queue demand %q", got, "model-small")
	}

	// Releasing the queue demand leaves no standing demand: stay.
	rt.Demand(wire.ProfileDemand{
		DemandID: "d1", Entry: "remote-device-b", Profile: nil,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 1_730_000_300,
	})
	if got := rt.Decide("model-chat"); got != "" {
		t.Errorf("decision with no standing demand = %q, want stay", got)
	}
}

func TestQueueDemandKeepsAdmittedPriorityOrder(t *testing.T) {
	clock := &switchClock{now: time.Unix(1_730_000_000, 0)}
	rt, err := NewIdleRuntime(
		ProfilePolicy{Anchor: "model-chat", IdleGrace: 300 * time.Second},
		DefaultDemandPreemption, clock.Now, func(string) {})
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}

	// Two unmet queue rows: the stronger band (P2 — band 1 is the strongest,
	// docs/an internal design note; the original _remote_profile_policy._ordered_pending
	// sorts ascending) steers the target, the priority fact carried unchanged.
	// The P4 row holds the earlier demand id, so only the band can pick P2.
	rt.Demand(queueDemandRow("d1", "agentcpm", 4))
	rt.Demand(queueDemandRow("d2", "model-small", 2))
	clock.Advance(75 * time.Second)
	if got := rt.Decide("model-chat"); got != "model-small" {
		t.Errorf("decision = %q, want the P2 demand %q over the P4 one", got, "model-small")
	}

	// The weaker-band row steers only once the stronger one is gone (ties
	// break by the oldest continuous unmet anchor, but priority bands rank
	// first).
	rt.Demand(wire.ProfileDemand{
		DemandID: "d2", Entry: "remote-device-b", Profile: nil,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 1_730_000_400,
	})
	clock.Advance(75 * time.Second)
	if got := rt.Decide("model-chat"); got != "agentcpm" {
		t.Errorf("decision after the release = %q, want %q", got, "agentcpm")
	}
}

// TestStandingSatisfiedDemandPinsLoadedProfilePastGrace (Defect 2's
// regression): a named demand row naming the LOADED profile is satisfied but
// STANDING — the row's life is the job's wait (the queue releases it when the
// job terminates) — so it PINS the loaded profile against the idle return
// even past the grace (INV-execution-12 rule 4 fires "with NO demand"; the
// the original's _remote_profile_policy kept the demanded profile while a pending
// named job stood). The anchor flip fires only once the row is released (and
// the grace has lapsed).
func TestStandingSatisfiedDemandPinsLoadedProfilePastGrace(t *testing.T) {
	clock := &switchClock{now: time.Unix(1_730_000_000, 0)}
	rt, err := NewIdleRuntime(
		ProfilePolicy{Anchor: "model-chat", IdleGrace: 300 * time.Second},
		DefaultDemandPreemption, clock.Now, func(string) {})
	if err != nil {
		t.Fatalf("NewIdleRuntime: %v", err)
	}
	// Real activity anchors the grace; the job's queued wait keeps the row
	// alive, naming the loaded profile (satisfied).
	rt.Observe(slot.ActivityNotice{
		JobID: "j", Kind: slot.ActivityReal, Phase: slot.PhaseActivityComplete, At: clock.Now(),
	})
	rt.Demand(queueDemandRow("d1", "model-small", 3))
	clock.Advance(350 * time.Second) // past the idle grace

	if got := rt.Decide("model-small"); got != "" {
		t.Fatalf("a standing named row must pin the loaded profile past the grace (rule 4 fires with NO demand), got %q", got)
	}

	// The job terminates: the queue releases the row — the idle return fires.
	rt.Demand(wire.ProfileDemand{
		DemandID: "d1", Entry: "remote-device-b", Profile: nil,
		Source: wire.ProfileDemandSourceQueue, DemandOnly: true, At: 1_730_000_400,
	})
	if got := rt.Decide("model-small"); got != "model-chat" {
		t.Fatalf("after the row's release the idle return must fire (grace long lapsed), got %q", got)
	}
}
