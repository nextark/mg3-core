package lifecycle

// unitstop_coalesce_test.go — the unit-stop coalescing (INV-execution-24): the unit-stop path actuates ONE
// unitControl.Stop per unit per stop-completion. A unit that is already stopped
// (confirmed) or has a stop in flight is not appctl stop-ed again by a later
// stop record for the same unit; every record still emits its own phase=stopped
// line, so the arbiter and the demand ledger are unchanged. A failed stop does
// not confirm (the next record may still stop it); the confirmed state resets on
// start.
//
// Live evidence (the row): the card-2 model-s unit stopped SEVEN times in two
// seconds (one per render grant), the card-1 model-b unit TWICE in one second —
// each redundant appctl stop a redundant systemd round-trip against an
// already-stopping unit. The first grant owns the stop; the later grants observe
// it.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// countingUnitControl is a UnitControl that counts Stop calls per unit and can
// script a failing stop. It scripts is-active answers like fakeUnitControl.
// mu guards every map: the stop actuations run in a goroutine (RecordGrant
// spawns actuateStop) while the test goroutine reads the counters and scripts
// failures — an unlocked double here is a data race (the operator's "one
// lifecycle test failed in the candidate suite and passed in isolation":
// -race reproduced the race on all four coalesce tests, 5/5 runs). The
// production gate is correct (unitStopMu guards unitStops); the defect is the
// test double. Sibling fakeUnitControl (unitstop_test.go) guards the same way.
type countingUnitControl struct {
	mu       sync.Mutex
	stops    map[string]int
	starts   map[string]int
	active   map[string]bool
	failStop map[string]bool
}

func newCountingUnitControl(active map[string]bool) *countingUnitControl {
	return &countingUnitControl{stops: map[string]int{}, starts: map[string]int{}, active: active, failStop: map[string]bool{}}
}

func (c *countingUnitControl) Stop(_ context.Context, unit string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stops[unit]++
	if c.failStop[unit] {
		return errors.New("appctl stop refused")
	}
	c.active[unit] = false
	return nil
}

func (c *countingUnitControl) Start(_ context.Context, unit string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.starts[unit]++
	c.active[unit] = true
	return nil
}

// startCount reads the Start counter under the fake's lock.
func (c *countingUnitControl) startCount(unit string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.starts[unit]
}

func (c *countingUnitControl) IsActive(_ context.Context, unit string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active[unit], nil
}

// stopCount reads the Stop counter under the fake's lock (the actuation runs
// in its own goroutine).
func (c *countingUnitControl) stopCount(unit string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stops[unit]
}

// setFail scripts the unit's next Stop result under the fake's lock (the test
// goroutine writes, the actuation goroutine reads).
func (c *countingUnitControl) setFail(unit string, fail bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failStop[unit] = fail
}

// recordStopFor grants one stop decision for the test card's resident (model-chat)
// and actuates it synchronously is NOT possible (RecordGrant spawns a
// goroutine), so the test waits for the actuation's evidence instead.
func recordStopFor(m *Manager, card, job string) {
	m.RecordGrant(wire.RuntimeGrant{
		Entry: card, Runtime: "model-chat", Decision: wire.RuntimeDecisionStop,
		GrantID: "gpu-persona-a-" + job, JobID: job,
		ExpiresAt: float64(time.Now().Add(300 * time.Second).Unix()),
	})
}

// countStoppedStates counts the phase=stopped emissions in the states sink.
func countStoppedStates(states *[]string) int {
	statesMu.Lock()
	defer statesMu.Unlock()
	n := 0
	for _, s := range *states {
		if contains(s, `"phase":"stopped"`) {
			n++
		}
	}
	return n
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// TestNStopRecordsForOneUnitActuateOneStop: N (then two) stop records for the
// SAME unit arrive; exactly ONE unitControl.Stop call fires; every record still
// emits its own phase=stopped line (the arbiter/demand ledger read is unchanged).
func TestNStopRecordsForOneUnitActuateOneStop(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// Seven stop records for the same resident unit (the card-2 model-s burst).
	const records = 7
	for i := 0; i < records; i++ {
		recordStopFor(m, card, "video-"+itoa(i))
	}
	// Wait for every record's actuation to emit its own stopped line.
	waitForUnit(t, func() bool { return countStoppedStates(&states) >= records })

	if got := uc.stopCount(resident); got != 1 {
		t.Fatalf("unitControl.Stop(%s) fired %d times, want exactly 1 (one stop per unit per stop-completion)", resident, got)
	}
	// Every record emitted its own phase=stopped line (the ledger is unchanged).
	if got := countStoppedStates(&states); got != records {
		t.Fatalf("phase=stopped emissions = %d, want %d (every record emits its own line)", got, records)
	}
}

// TestAnAlreadyStoppedUnitIssuesNoStopButStillEmitsStopped: a stop record for a
// unit whose stop-completion ALREADY happened (confirmed stopped by a prior
// stop) issues no appctl stop and emits phase=stopped with the drain proven from
// that confirmed stop (the row's "already stopped (inactive)" contrast).
func TestAnAlreadyStoppedUnitIssuesNoStopButStillEmitsStopped(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// The first stop-completion: it stops the unit and confirms it.
	recordStopFor(m, card, "video-first")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 1 })
	afterFirst := uc.stopCount(resident)

	// A later stop record for the SAME unit (already stopped): no additional
	// appctl stop, but it still emits its own phase=stopped line.
	recordStopFor(m, card, "video-after")
	waitForUnit(t, func() bool { return countStoppedStates(&states) >= 2 })

	if got := uc.stopCount(resident); got != afterFirst {
		t.Fatalf("an already-stopped unit must issue no appctl stop: Stop count went %d -> %d", afterFirst, got)
	}
	// Both records emitted their own phase=stopped line (the ledger is unchanged).
	if got := countStoppedStates(&states); got != 2 {
		t.Fatalf("phase=stopped emissions = %d, want 2 (every record emits its own line)", got)
	}
}

// TestAFailedStopDoesNotConfirmTheUnit: a FAILED stop does not mark the unit
// confirmed — a later stop record for the same unit may still stop it (the unit
// is not proven stopped).
func TestAFailedStopDoesNotConfirmTheUnit(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	uc.setFail(resident, true) // the first stop fails
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// First record: the stop fails (not confirmed).
	recordStopFor(m, card, "video-fail")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 1 })

	// Clear the failure; a later record may still stop the unit.
	uc.setFail(resident, false)
	recordStopFor(m, card, "video-retry")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 2 })

	if got := uc.stopCount(resident); got < 2 {
		t.Fatalf("after a failed stop, a later record must be able to stop the unit again, got %d Stop calls", got)
	}
}

// TestTheConfirmedStopStateResetsOnStart: a confirmed-stopped unit that is
// started again has its stop-coalescing state reset — the next stop record for
// that unit stops it again (the confirmed state must not outlive the start).
//
// The post-start stop is actuated through the UNIT-stop path (not the child
// path): a stop record while a live Backend record stands routes to the child
// path (actuateStop's b != nil branch), which stops the unit through its own
// drain and never consults the gate. To exercise the reset the unit must be
// stopped through the unit-stop path twice around a start: once to CONFIRM it
// (no backend record stands), then start (the reset), then stop again (still no
// backend record, so the record routes to the unit path and the gate decides).
func TestTheConfirmedStopStateResetsOnStart(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// Stop the resident through the unit path: it stops and CONFIRMS the unit
	// (no backend record stands, so the record routes to the unit-stop path).
	recordStopFor(m, card, "video-stop")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 1 })
	m.unitStopMu.Lock()
	confirmed := m.unitStops[resident].confirmed
	m.unitStopMu.Unlock()
	if !confirmed {
		t.Fatalf("the first stop did not confirm the unit: %+v", m.unitStops[resident])
	}

	// Start it again (the reset). The start transaction clears the confirmed
	// state — a confirmed-stopped unit must not stay "confirmed stopped" across
	// the start that brings it back.
	if _, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	m.unitStopMu.Lock()
	stillConfirmed := m.unitStops[resident].confirmed
	m.unitStopMu.Unlock()
	if stillConfirmed {
		t.Fatalf("the start did not reset the confirmed stop state: %+v", m.unitStops[resident])
	}
	uc.active[resident] = true // the start brings it back

	// A later stop record for the unit stops it again (the reset let it through).
	recordStopFor(m, card, "video-stop-again")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 2 })

	if got := uc.stopCount(resident); got < 2 {
		t.Fatalf("after a start reset, a later stop must actuate again, got %d Stop calls", got)
	}
}

// TestARestoreStartResetsTheConfirmedStopState is the release-side restore
// half of the confirmed-state reset invariant (INV-execution-24): the
// confirmed-stopped state must not outlive ANY start that brings the unit
// back. RestoreUnitResident is the THIRD start path (startLocked's resident
// branch and startManagedUnit already reset); before the fix it started the
// resident WITHOUT resetting, so the next stop record skipped the actuator
// (the gate read confirmed=true) and reported drain_proven=true on a LIVE
// unit — one unitControl.Stop across two grants (the operator's repro).
//
// Same routing as TestTheConfirmedStopStateResetsOnStart: no backend record
// stands, so the stop records route to the unit-stop path and the gate
// decides; the restore takes the direct unit start (no record for the
// resident).
func TestARestoreStartResetsTheConfirmedStopState(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// Stop the resident through the unit path: it stops and CONFIRMS the unit
	// (no backend record stands, so the record routes to the unit-stop path).
	recordStopFor(m, card, "video-stop")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 1 })
	m.unitStopMu.Lock()
	confirmed := m.unitStops[resident].confirmed
	m.unitStopMu.Unlock()
	if !confirmed {
		t.Fatalf("the first stop did not confirm the unit: %+v", m.unitStops[resident])
	}

	// The release-side restore brings the unit back through its unit. The
	// restore is the third start path: the confirmed-stopped state must not
	// outlive it (a failed restore start does NOT reset — the unit didn't
	// come back; here the start succeeds).
	if !m.RestoreUnitResident(context.Background(), card, "model-chat") {
		t.Fatalf("the restore must report the unit path handled")
	}
	m.unitStopMu.Lock()
	stillConfirmed := m.unitStops[resident].confirmed
	m.unitStopMu.Unlock()
	if stillConfirmed {
		t.Fatalf("the restore-side start did not reset the confirmed stop state: %+v", m.unitStops[resident])
	}

	// A later stop record for the unit stops it AGAIN: the actuator fires on
	// the live unit (a real appctl stop, not a cached confirm), so the
	// drain_proven the record reports is honest.
	recordStopFor(m, card, "video-stop-again")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 2 })

	if got := uc.stopCount(resident); got != 2 {
		t.Fatalf("after a restore-side start, the next stop must actuate again (2 Stop calls across two grants), got %d", got)
	}
}

// TestAnExternallyRestartedUnitInvalidatesTheConfirmedStop is the 2026-12-15
// wedge pin (the permanent fix's regression): the confirmed-stopped state must
// not outlive a start that never went through the manager's start paths. The
// live incident: the arbiter's stop confirmed the card-2 model-s unit stopped
// (a clean appctl stop), an operator's RAW `appctl restart` brought it back
// outside every manager start path, the engine then crashed and Restart=always
// resurrected it — and every stop record for the next 50+ minutes skipped the
// actuator (the gate read confirmed=true) and emitted only its phase=stopped
// line while the live unit held the card.
//
// The gate re-proves a confirmation against the unit's own is-active answer: an
// ACTIVE unit invalidates it and the next stop record actuates. This test drives
// exactly that: stop (confirm) -> the unit comes back with no manager path in
// sight (externalStart) -> the next stop record must actuate again.
func TestAnExternallyRestartedUnitInvalidatesTheConfirmedStop(t *testing.T) {
	t.Parallel()
	const resident = "mg3-llm-model-medium-27b.service"
	uc := newCountingUnitControl(map[string]bool{resident: true})
	var states []string
	m, card := unitManagerCounting(t, uc, &states)

	// Stop the resident through the unit path: it stops and CONFIRMS the unit
	// (no backend record stands, so the record routes to the unit-stop path).
	recordStopFor(m, card, "video-stop")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 1 })
	m.unitStopMu.Lock()
	confirmed := m.unitStops[resident].confirmed
	m.unitStopMu.Unlock()
	if !confirmed {
		t.Fatalf("the first stop did not confirm the unit: %+v", m.unitStops[resident])
	}

	// The unit comes back with NO manager start path in sight: a raw
	// `appctl restart` or systemd's Restart=always after a crash. No
	// unitStopReset runs — the confirmed state stands, and that is exactly
	// what the gate must now survive.
	uc.mu.Lock()
	uc.active[resident] = true
	uc.mu.Unlock()

	// The next stop record for the unit: the gate re-proves the confirmation
	// against the unit's live is-active answer, finds the unit ACTIVE, and
	// opens — the record's stop actuates on the live unit (a real appctl stop,
	// not a cached confirm).
	recordStopFor(m, card, "video-stop-again")
	waitForUnit(t, func() bool { return uc.stopCount(resident) >= 2 })

	if got := uc.stopCount(resident); got != 2 {
		t.Fatalf("after an external restart the next stop must actuate again (2 Stop calls across two stop-completions), got %d", got)
	}
	// The record still emits its own phase=stopped line (the ledger-unchanged
	// contract holds through the invalidation).
	waitForUnit(t, func() bool { return countStoppedStates(&states) >= 2 })
}

// unitManagerCounting is unitManager over a countingUnitControl (the same
// registry: the card-b-style card's resident is model-chat / its unit).
func unitManagerCounting(t *testing.T, uc *countingUnitControl, states *[]string) (*Manager, string) {
	t.Helper()
	return unitManager(t, uc, states)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
