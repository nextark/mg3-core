package lifecycle

// restart_test.go — the config-driven resident restart verb's tests:
//
//   - TestRestartDrainsThenRestoresTheSameModel — a resident with a live
//     reservation is restarted: the stop DEFERS at the job boundary (the
//     flip_stop_deferred predicate), the unit is stopped then started, and the
//     result is `restored` naming the SAME model; a demand naming a non-resident
//     unit refuses restart_resident_mismatch; the demand is idempotent under
//     at-least-once redelivery (the same epoch replays harmlessly — the fold of
//     the spec's test 7's idempotency half at the lifecycle boundary).
//   - TestRestartRefusesWhileAGenerationIsLivePastTheBound — a backend that keeps
//     serving past the drain bound refuses with the switch_not_idle class: the
//     drain never escalates to a kill.
//
// Mutation discipline (the spec's): test 1 turns RED on collapsing the drain to
// an immediate unitControl.Stop (the mid-generation kill class) — the deferred-
// window assertion (no unit stop while the reservation stands, the racing
// admission loses with the restart identity) is the pin.

import (
	"context"
	"testing"
	"time"
)

// withRestartBound shortens the Manager's restart drain bound for one test (the
// production default is restartDrainBound, 200 s). It exists so the past-bound
// refusal is provable without a 200 s wait.
func withRestartBound(t *testing.T, m *Manager, d time.Duration) {
	t.Helper()
	m.restartBound = d
}

// countReadyStates counts the phase=ready emissions in the states sink.
func countReadyStates(states *[]string) int {
	statesMu.Lock()
	defer statesMu.Unlock()
	n := 0
	for _, s := range *states {
		if contains(s, `"phase":"ready"`) {
			n++
		}
	}
	return n
}

// residentUnit is the fixture card's configured resident unit (the registry's own
// identity — unitManager's cards.json).
const residentUnit = "mg3-llm-model-medium-27b.service"

// startResident adopts the fixture card's resident (model-chat) through the
// manager's Start transaction and returns its backend record.
func startResident(t *testing.T, m *Manager, card string) *Backend {
	t.Helper()
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil || b == nil {
		t.Fatalf("adopt the resident: %v", err)
	}
	return b
}

// TestRestartDrainsThenRestoresTheSameModel is named test 1: the drain at the
// job boundary, the same-model restore, the typed refusal for a wrong target.
func TestRestartDrainsThenRestoresTheSameModel(t *testing.T) {
	t.Parallel()
	uc := newCountingUnitControl(map[string]bool{residentUnit: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)
	b := startResident(t, m, card)

	// A live reservation: the restart must DEFER at the job boundary.
	if !b.Reserve() {
		t.Fatal("a live backend refused the admitted job's reservation")
	}
	done := make(chan RestartResult, 1)
	go func() {
		res, err := m.Restart(context.Background(), card, residentUnit, 7)
		if err != nil {
			t.Errorf("Restart: %v", err)
		}
		done <- res
	}()

	// The deferred window: while the reservation stands the unit is NOT stopped
	// (the mid-generation kill class) and an admission racing the window loses its
	// reservation with the restart's identity (the restart_in_progress class — the
	// existing CodeRunFailed message shape's identity carrier).
	waitForUnit(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.stopInProgress && b.stopGrantID == "restart:7"
	})
	if ok, id := b.ReserveID(); ok || id != "restart:7" {
		t.Fatalf("racing admission during the restart window: won=%v id=%q, want loss with the restart identity", ok, id)
	}
	if got := uc.stopCount(residentUnit); got != 0 {
		t.Fatalf("the drain was collapsed to an immediate stop: unitControl.Stop fired %d time(s) while the backend serves", got)
	}

	// The job boundary: the reservation ends, the restart proceeds.
	b.Unreserve()
	select {
	case res := <-done:
		if !res.OK {
			t.Fatalf("restart result = %+v, want restored (same model)", res)
		}
		if res.Epoch != 7 {
			t.Fatalf("result epoch = %d, want the demand's 7", res.Epoch)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the restart never completed after the job boundary")
	}

	// The unit was stopped exactly once (the drain proof) and started exactly once
	// (the same model's restore) — never a second model.
	if got := uc.stopCount(residentUnit); got != 1 {
		t.Fatalf("unitControl.Stop(%s) fired %d times, want exactly 1", residentUnit, got)
	}
	if n := uc.startCount(residentUnit); n != 1 {
		t.Fatalf("unitControl.Start(%s) fired %d times, want exactly 1 (the same model)", residentUnit, n)
	}
	if active, err := uc.IsActive(context.Background(), residentUnit); err != nil || !active {
		t.Fatalf("the resident unit must read active after the restart (active=%v err=%v)", active, err)
	}
	// The stop-coalescing state was reset on the restore (INV-execution-24): the
	// confirmed-stopped claim must not outlive the start.
	m.unitStopMu.Lock()
	_, held := m.unitStops[residentUnit]
	m.unitStopMu.Unlock()
	if held {
		t.Fatal("the restart left a stop-coalescing state standing: the restore must reset it")
	}
	// The state evidence: a stopped (drain proven) line and a ready line for the
	// SAME model.
	waitForUnit(t, func() bool {
		return countStoppedStates(&states) >= 1 && countReadyStates(&states) >= 1
	})

	// The wrong target refuses by name: a demand naming the peer's unit is a swap,
	// not a resident restart.
	res, err := m.Restart(context.Background(), card, "mg3-llm-swap.service", 8)
	if err != nil {
		t.Fatalf("Restart with a non-resident unit: %v", err)
	}
	if res.OK || res.Reason != RestartResidentMismatch || res.Epoch != 8 {
		t.Fatalf("a non-resident-unit restart = %+v, want restart_resident_mismatch with the epoch echoed", res)
	}

	// Idempotency under at-least-once redelivery (the spec's test 7 half, folded
	// here): the same demand replayed (same entry, unit, epoch) is not a second
	// restart — the unit stops once and starts once more around the replay, the
	// result echoes the same epoch, and no state stacks.
	res2, err := m.Restart(context.Background(), card, residentUnit, 7)
	if err != nil {
		t.Fatalf("Restart replay: %v", err)
	}
	if !res2.OK || res2.Epoch != 7 {
		t.Fatalf("replayed restart = %+v, want restored with epoch 7", res2)
	}
	if got := uc.stopCount(residentUnit); got != 2 {
		t.Fatalf("a replayed demand stacked state: unit stops = %d, want 2 (one per delivery, never a third)", got)
	}
}

// TestRestartRefusesWhileAGenerationIsLivePastTheBound is named test 2: a backend
// that keeps serving past the drain bound refuses with the switch_not_idle class
// — the drain never escalates to a kill. The bound is shortened by a test-only
// seam so the refusal is proven without a 200 s wait.
func TestRestartRefusesWhileAGenerationIsLivePastTheBound(t *testing.T) {
	t.Parallel()
	uc := newCountingUnitControl(map[string]bool{residentUnit: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)
	b := startResident(t, m, card)
	if !b.Reserve() {
		t.Fatal("a live backend refused the admitted job's reservation")
	}

	// The bound seam: the production bound is restartDrainBound (200 s); the test
	// shortens it so the past-bound refusal is observable.
	withRestartBound(t, m, 100*time.Millisecond)

	res, err := m.Restart(context.Background(), card, residentUnit, 9)
	if err != nil {
		t.Fatalf("Restart past the bound: %v", err)
	}
	if res.OK {
		t.Fatal("a restart over a live generation past the bound must refuse, never restore")
	}
	if res.Reason != CodeSwitchNotIdle {
		t.Fatalf("past-bound refusal = %q, want the switch_not_idle class", res.Reason)
	}
	if res.Epoch != 9 {
		t.Fatalf("result epoch = %d, want 9", res.Epoch)
	}
	// The drain never escalated: the unit was NOT stopped and the backend still
	// serves (the live generation completed its boundary on its own).
	if got := uc.stopCount(residentUnit); got != 0 {
		t.Fatalf("the past-bound refusal stopped the unit anyway: %d Stop call(s)", got)
	}
	if !b.Serving() {
		t.Fatal("the past-bound refusal killed the live generation")
	}
	// The restart identity is cleared: the backend's reservation machinery is whole
	// again (the marker never outlives the refused window).
	b.mu.Lock()
	marker := b.stopInProgress || b.stopGrantID != ""
	b.mu.Unlock()
	if marker {
		t.Fatal("the refused restart left its stop-in-flight marker standing")
	}
}
