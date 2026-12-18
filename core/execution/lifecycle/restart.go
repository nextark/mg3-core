package lifecycle

// restart.go — the config-driven resident restart verb.
//
// THE DEFECT the row names: a one-line engine config edit + a raw
// `mg3-appctl restart` read as a plain resident stop, so the arbiter released
// the interactive hold and a queued different-model job claimed and flipped the
// card seven times in 25 minutes, cutting three live generations. The ruling
// (option b): a CODE-CONTROLLED RESTART VERB — this Manager.Restart, under ONE
// host-lock acquisition (the Swap shape), draining at the job boundary and
// restoring the SAME model. The verb is the plane's one actuation the arbiter
// did NOT decide, so the arbiter is TOLD (its bounded restart record,
// core/control/arbiter/restart.go) — it never gates the verb and the plane never
// releases any arbiter hold.
//
// The verb NEVER names a second model: the demand is {entry, unit, epoch} and
// the restored model is the card's CONFIGURED resident (residentModelOf — the
// registry's identity, INV-config-5). A demand naming a non-resident unit
// refuses restart_resident_mismatch by name (it is a resident restart, not a
// swap). A raw `mg3-appctl restart` stays possible as the operator's escape hatch
// but carries no coordination (the ruling's wording): the un-coordinated path is
// a departure the arbiter's release machinery owns.
//
// The drain is the flip's stop reused, never a new drain: actuateStop's own rule
// (grants.go — `flip_stop_deferred`) — while the backend serves live work the
// restart DEFERS at the job boundary under restartDrainBound (the slot's
// runtimeDrainBound, the swap's own bound; never an immediate unitControl.Stop on
// a serving backend — the mid-generation kill class). Jobs admitted after the
// boundary lose ReserveID with the restart identity ("restart:<epoch>") and
// answer the existing CodeRunFailed message shape (the restart_in_progress class
// — NO new wire code, INV-execution-15's frozen vocabulary).

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// Restart refusal reasons — the correlated result's named vocabulary
// (wire.RestartResult.Reason). The drain bound's refusal is the stop route's own
// named class (CodeSwitchNotIdle, switchtransaction.go).
const (
	// RestartUnitActive: the unit reads active with a DIFFERENT model loaded —
	// a departure, not a restart target.
	RestartUnitActive = "restart_unit_active"
	// RestartResidentMismatch: the named unit is not the card's configured
	// resident unit — the verb refuses by name, it is a resident restart.
	RestartResidentMismatch = "restart_resident_mismatch"
	// RestartUnitFailed: the sanctioned unit stop or start refused.
	RestartUnitFailed = "restart_unit_failed"
)

// restartDrainBound is the drain's bound: the slot's runtimeDrainBound (the
// swap's own bound — slot/actor.go) re-declared here because that constant is
// slot-private. A restart that cannot drain within the bound answers the
// switch_not_idle class: the drain never escalates to a kill.
const restartDrainBound = 200 * time.Second

// restartPollInterval is the drain wait's poll cadence (the unit's own liveness
// answers are the truth; the backend's serving count is the flip's stop's
// predicate, re-checked here).
const restartPollInterval = 25 * time.Millisecond

// restartDrainWindow is the Manager's drain bound: the configured seam (the
// test's shortening) or the production default.
func (m *Manager) restartDrainWindow() time.Duration {
	if m.restartBound > 0 {
		return m.restartBound
	}
	return restartDrainBound
}

// RestartResult is the verb's outcome (the lifecycle-local shape; the router
// maps it onto wire.RestartResult with the entry/unit/epoch echoed): OK names
// `restored` (drain proven + the unit active again, the same model), the refusal
// names the exact gap (Restart* reasons above, or CodeSwitchNotIdle for the
// drain bound).
type RestartResult struct {
	// Epoch echoes the demand's restart epoch (the idempotency marker).
	Epoch int64
	// OK reports the restart restored the resident.
	OK bool
	// Reason names the refusal (empty on success).
	Reason string
	// Detail carries the refusal's own words (empty when none).
	Detail string
}

// checkRestartUnitGrammar re-checks the lifecycle boundary's closed unit grammar
// (the appctl helper's <prefix>*.service shape — unitcontrol.go's
// checkUnitGrammar rule, re-declared here because that check is a method on the
// production control and the verb must refuse a malformed unit by name BEFORE
// any seam call). The wire stays config-free; the grammar is the boundary's.
func checkRestartUnitGrammar(unit string) error {
	if !strings.HasPrefix(unit, unitNamePrefix) || !strings.HasSuffix(unit, ".service") ||
		strings.ContainsAny(unit, " \t\n\r/;|&$`\\\"'") {
		return refuse(CodeNoLaunchSpec, "resident unit %q is not a plain %s*.service name", unit, unitNamePrefix)
	}
	return nil
}

// Restart runs one config-driven resident restart of `unit` on `card` under ONE
// host-lock acquisition (the Swap shape, INV-execution-6): drain at the job
// boundary, then restore the card's configured resident through its unit. It is
// the row's sanctioned path: a raw appctl restart carries no coordination and
// this verb is the only path that keeps the resident's hold.
//
// The transaction:
//
//  1. the resident check — the card must be governed and its configured resident
//     unit must be the named unit (else restart_resident_mismatch); no unit
//     control seam is a named refusal (restart_unit_failed);
//  2. the drain — while the card's resident backend serves live work the restart
//     DEFERS at the job boundary under restartDrainBound (the actuateStop
//     `flip_stop_deferred` predicate); a backend still serving past the bound
//     answers the switch_not_idle class — never a kill. A backend reads ACTIVE
//     at this point is a departure (restart_unit_active);
//  3. the stop proof — the materialized backend's stop (stopLocked: the
//     sanctioned unit stop + the drain proof + the excluded runtime's VRAM floor)
//     or, with no record, the unit's own stop through the stop-coalescing gate
//     (unitStopGate/Finished, INV-execution-24);
//  4. the restore — the same model's unit started through the resident branch's
//     primitives (proveResidentStartVRAM + unitControl.Start + unitStopReset, the
//     restore discipline grants.go's RestoreUnitResident carries); the state
//     evidence rides emitUnitState exactly like the release-side restore.
//
// The racing admissions: during the drain/stop window the backend's
// stopInProgress marker carries the restart identity ("restart:<epoch>"), so a
// completion racing the restart loses ReserveID with that identity and rides the
// existing CodeRunFailed message shape (restart_in_progress class).
func (m *Manager) Restart(ctx context.Context, card, unit string, epoch int64) (RestartResult, error) {
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	return m.restartLocked(ctx, card, unit, epoch)
}

// restartLocked is Restart's transaction body (the host lock is held).
func (m *Manager) restartLocked(ctx context.Context, card, unit string, epoch int64) (RestartResult, error) {
	fail := func(reason string, format string, args ...any) (RestartResult, error) {
		detail := fmt.Sprintf(format, args...)
		log.Printf("restart_refused card=%s unit=%s epoch=%d reason=%s %s", card, unit, epoch, reason, detail)
		return RestartResult{Epoch: epoch, Reason: reason, Detail: detail}, nil
	}
	if err := checkRestartUnitGrammar(unit); err != nil {
		return fail(RestartUnitFailed, "unit %q fails the unit grammar: %v", unit, err)
	}
	if _, ok := m.reg.Card(card); !ok {
		return fail(RestartResidentMismatch, "card %q is not governed by this registry", card)
	}
	if m.residentUnitOf(card) != unit {
		return fail(RestartResidentMismatch,
			"unit %q is not the card %q's configured resident unit (%q): the verb restarts the resident, never a swap",
			unit, card, m.residentUnitOf(card))
	}
	if m.unitControl == nil {
		return fail(RestartUnitFailed, "no unit control seam: the resident cannot be stopped or started")
	}
	model := m.residentModelOf(card)

	m.mu.Lock()
	b := m.backends[model]
	if b != nil && (b.card != card || b.Stopped()) {
		b = nil
	}
	m.mu.Unlock()
	if b == nil {
		// THE DEPARTURE HALF: no backend record for the resident. A unit that
		// reads ACTIVE with a DIFFERENT model loaded is a departure, not a
		// restart target (the verb never acts against a card whose resident unit
		// has been replaced by a peer's runtime): the peer's drain is the
		// flip/restore machinery's, not this verb's.
		for _, peer := range m.managedPeersOf(card, "") {
			if peer.Name == unit {
				continue
			}
			if active, err := m.unitControl.IsActive(ctx, peer.Name); err == nil && active {
				return fail(RestartUnitActive,
					"a different model's unit %q is active on card %q: the restart target's resident is departed", peer.Name, card)
			}
		}
	}
	if b != nil && b.Serving() {
		// The drain: defer at the job boundary under the bound — the flip's stop's
		// own predicate (actuateStop's flip_stop_deferred), never a mid-generation
		// kill. The restart identity rides the backend's stop-in-flight marker so an
		// admission racing the window loses with it (the restart_in_progress class,
		// the existing CodeRunFailed shape).
		b.mu.Lock()
		b.stopInProgress = true
		b.stopGrantID = "restart:" + strconv.FormatInt(epoch, 10)
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.stopInProgress = false
			b.stopGrantID = ""
			b.mu.Unlock()
		}()
		deadline := time.Now().Add(m.restartDrainWindow())
		log.Printf("restart_drain_deferred runtime=%s entry=%s epoch=%d (the backend is serving live work; the restart waits for its job boundary)",
			model, card, epoch)
		for b.Serving() {
			if err := ctx.Err(); err != nil {
				return fail(RestartUnitFailed, "restart context ended during the drain: %v", err)
			}
			if time.Now().After(deadline) {
				return fail(CodeSwitchNotIdle,
					"the resident %q is still serving live work %s into the drain: the restart never escalates to a kill",
					model, restartDrainBound)
			}
			select {
			case <-ctx.Done():
				return fail(RestartUnitFailed, "restart context ended during the drain: %v", ctx.Err())
			case <-time.After(restartPollInterval):
			}
		}
	}
	// The stop proof: the materialized backend's stop (the drain proof + the
	// excluded runtime's VRAM floor), or with no record the unit's own stop
	// through the coalescing gate.
	if b != nil {
		if _, err := m.stopLocked(ctx, b, "restart epoch="+strconv.FormatInt(epoch, 10)); err != nil {
			return fail(RestartUnitFailed, "the resident's stop refused: %v", err)
		}
	} else {
		if active, err := m.unitControl.IsActive(ctx, unit); err == nil && active {
			if m.unitStopGate(ctx, unit) {
				if err := m.unitControl.Stop(ctx, unit); err != nil {
					m.unitStopFinished(unit, err)
					return fail(RestartUnitFailed, "the unit's stop refused: %v", err)
				}
				m.unitStopFinished(unit, nil)
			}
		}
		m.emitUnitState(model, PhaseStopped, true, "restart epoch="+strconv.FormatInt(epoch, 10))
	}

	// The restore: the SAME model's unit — the resident branch's primitives (the
	// floor proof, the unit start, the stop-coalescing reset). The verb never
	// names a second model; an unproven floor refuses by name.
	if err := m.proveResidentStartVRAM(ctx, card, 0); err != nil {
		return fail(RestartUnitFailed, "the resident's start floor is unproven: %v", err)
	}
	m.emitUnitState(model, PhaseStarting, false, "")
	if err := m.unitControl.Start(ctx, unit); err != nil {
		m.emitUnitState(model, PhaseStopped, false, "restart_start_failed")
		return fail(RestartUnitFailed, "the unit's start refused: %v", err)
	}
	// The unit is the resident's runner again: clear its stop-coalescing state
	// (INV-execution-24 — the confirmed-stopped claim must not outlive the start)
	// and publish the ready state exactly like the release-side restore.
	m.unitStopReset(unit)
	m.emitUnitState(model, PhaseReady, false, "")
	log.Printf("restart_restored card=%s unit=%s runtime=%s epoch=%d", card, unit, model, epoch)
	return RestartResult{Epoch: epoch, OK: true}, nil
}
