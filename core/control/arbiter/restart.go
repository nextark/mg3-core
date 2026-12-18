package arbiter

import "time"

// The arbiter's bounded restart record: the config-driven resident restart is a
// CODE-CONTROLLED VERB on the execution plane (Manager.Restart — drain at the job
// boundary, restore the same model). The verb is NOT gated by the arbiter (the
// ruling); the arbiter is TOLD through this record so the hold STANDS across the
// restart instead of being released like a plain stop.
//
// THE DEFECT the row names: a config edit + a raw appctl restart read as a plain
// resident stop, the arbiter released the interactive hold and a queued
// different-model job claimed and flipped the card seven times in 25 minutes,
// cutting three live generations. The fix: a restart demand mints a bounded
// window; under the window every model-changing demand is refused
// `restart_pending` and stands with its durable claim (INV-arbiter-11); a demand
// FOR the restarting unit's own model passes to the warm adopt. No flip, no stop
// decision and no stop-record is minted for a restart (the drain proof belongs to
// the plane; the `stoppedUnits` record keys on ARBITER stops, and a restart is not
// one).
//
// THE KEY SPACE IS ONE (the stoprecord law, stoprecord.go): the (card, unit) pair
// the demand NAMES — the same identity the execution plane's verb names and the
// unit's registry row carries (INV-config-5, registry truth). ONE mint site
// (NoteRestartDemand, the demand handler's call — the ruling's point: no channel
// to miss; the mint and the forward are one code path). The stream is at-least-once,
// so a redelivered demand re-mints the same key idempotently (a re-mint refreshes
// `at`, never stacks a second entry — the `stoppedUnits` map shape's own behavior).
// The read keys on the same pair; no mint diverges.
//
// BOUNDED STATE (the same shape as stoppedUnits): one entry per (card, unit). The
// window ends at the CORRELATED RESULT (the primary clear — the unit is back), at
// the TTL backstop (restartWindowTTL, the demand's bound plus margin — a window the
// plane never completed must not outlive the moment it described), or at a POSITIVE
// PEER-MODEL REPORT on the card (a departure: the card is no longer the restarting
// unit's card — the same clear a peer start spends a stop record). All reads and
// writes are under a.mu (the arbiter's one lock — no new lock, the stoprecord.go
// rule). Nothing unbounded.

// restartWindowTTL bounds how long a restart window stands without a result. It is
// the verb's own drain bound (200 s, restart.go's restartDrainBound) plus margin:
// a window the plane never completed must not outlive the moment it described. The
// value matches stopRecordTTL's rationale (the same constant family — D3: a code
// constant beside stopRecordTTL, no registry knob).
const restartWindowTTL = 10 * time.Minute

// restartWindow is one (card, unit) a restart demand named: the demand's epoch (an
// idempotency marker; a re-mint refreshes `at`, never stacks) and the mint moment
// (the TTL anchor). The model the demand's unit RUNS is carried too — the gate's
// same-model question is answered against it (the mint site resolves the unit's
// model from the registry; the arbiter never guesses — the demand handler is the
// one place that knows the unit it announced).
type restartWindow struct {
	epoch int64
	at    time.Time
	model string
}

// NoteRestartDemand mints (or idempotently re-mints) the restart window for
// (card, unit) at the demand arrival — the demand handler's one call, under a.mu,
// BEFORE forwarding the demand to the plane (the arbiter knows before the plane
// starts, so the window is closed around the whole actuation). It disarms the
// card's resident flag (the same call the flip's stop mint makes, grant.go's
// disarmResident — the armed flag may not outlive the actuation it describes) and
// journals the mint.
//
// model is the unit's own model key, resolved by the caller from the registry: the
// gate (restartPending) answers a same-model demand against it. The demand handler
// resolves it (it knows the unit it announced); a caller that cannot resolve the
// model must NOT mint (the route refuses by name — a window with no model could not
// answer the same-model question).
func (a *Arbiter) NoteRestartDemand(card, unit, model string, epoch int64, now time.Time) {
	if card == "" || unit == "" {
		return
	}
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	a.noteRestartDemand(card, unit, model, epoch, now)
}

// noteRestartDemand is NoteRestartDemand's body under a.mu (the caller holds the
// lock — the demand handler's one call, and the internal readers).
func (a *Arbiter) noteRestartDemand(card, unit, model string, epoch int64, now time.Time) {
	if a.restartWindows == nil {
		a.restartWindows = map[string]map[string]restartWindow{}
	}
	byUnit := a.restartWindows[card]
	if byUnit == nil {
		byUnit = map[string]restartWindow{}
		a.restartWindows[card] = byUnit
	}
	// The armed flag may not outlive the actuation it describes: the mint disarms
	// (never arms — the verb's mint can create no false armed state; a flip and a
	// restart on one card are serialized by both sides' host locks, the design's
	// cost note).
	a.disarmResident(card)
	byUnit[unit] = restartWindow{epoch: epoch, at: now, model: model}
	a.leaseEvent(card, nil, "restart_mint",
		sprintf("restart_pending: unit %s (model %s) epoch %d", unit, model, epoch),
		"", "INV-arbiter-5")
}

// NoteRestartResult clears the window at the correlated result of one demand — the
// PRIMARY clear: the unit is back (`restored`) or the verb refused and the window
// is spent. A result naming a window that never stood (or was already cleared), or
// whose epoch does not match the standing window's (a stale answer of a superseded
// demand), is a no-op (nothing cleared; the result is the plane's answer, never a
// mint, and never spends a window it does not describe).
func (a *Arbiter) NoteRestartResult(card, unit string, ok bool, epoch int64, now time.Time) {
	if card == "" || unit == "" {
		return
	}
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	a.noteRestartResult(card, unit, ok, epoch, now)
}

// noteRestartResult is NoteRestartResult's body under a.mu.
func (a *Arbiter) noteRestartResult(card, unit string, ok bool, epoch int64, now time.Time) {
	if a.restartWindows == nil {
		return
	}
	byUnit := a.restartWindows[card]
	rec, held := byUnit[unit]
	if !held {
		return
	}
	if rec.epoch != epoch {
		// A stale result (a redelivered demand's late answer, an epoch the mint
		// already superseded): the standing window is a DIFFERENT demand's and is
		// NOT spent by this answer — the line says why nothing was cleared.
		a.leaseEvent(card, nil, "restart_result_stale",
			sprintf("result epoch %d does not match the window's %d: nothing cleared", epoch, rec.epoch),
			"", "INV-arbiter-5")
		return
	}
	delete(byUnit, unit)
	if len(byUnit) == 0 {
		delete(a.restartWindows, card)
	}
	if !ok {
		// The verb refused: the card reads as a DEPARTURE afterwards (residency
		// unknown) — the existing release/restore machinery owns it; the window names
		// no restore debt (the design's departure half).
		a.leaseEvent(card, nil, "restart_result_refused",
			sprintf("restart_pending window closed refused: unit %s epoch %d", unit, rec.epoch),
			"", "INV-arbiter-5")
		return
	}
	a.leaseEvent(card, nil, "restart_result",
		sprintf("restored: unit %s epoch %d", unit, epoch), "", "INV-arbiter-5")
}

// restartPending is the grant path's ONE gate's read: a restart window stands on the
// card and the demand is NOT for the restarting unit's own model. It drops lapsed
// windows (TTL), answers (window, remaining) when the card is closed to a model
// change, and clears the window on a POSITIVE PEER-MODEL REPORT (the card's loaded
// runtime is neither the window's model nor its resident — a peer started on the
// card spends the window; the same model's unit is no longer the resident).
//
// The same-model question: the demand's OWN unit against the window's carried model
// (the mint site's registry read). The window's model is required at mint: the
// demand handler resolves the unit's model from the registry and passes it, so the
// gate never guesses (an unresolvable model at the route is a named refusal there —
// a window with no model could not answer the same-model question at all). The gate
// does NOT read laneUnit: on a card with a configured resident laneUnit collapses
// every managed demand to the resident, which would make every managed demand look
// same-model — the flipping machinery's stopTarget/laneUnit reads stay theirs (the
// diff must not touch the flip path — the review's own rule).
func (a *Arbiter) restartPending(card string, req Request, now time.Time) (restartWindow, time.Duration) {
	if a.restartWindows == nil {
		return restartWindow{}, 0
	}
	byUnit := a.restartWindows[card]
	if len(byUnit) == 0 {
		return restartWindow{}, 0
	}
	for unit, rec := range byUnit {
		// The TTL backstop: a window the plane never completed closes here — the
		// card reads as a plain departure afterwards and the existing
		// release/restore machinery owns it (no state survives the TTL).
		if !now.Before(rec.at.Add(restartWindowTTL)) {
			delete(byUnit, unit)
			continue
		}
		// The departure clear: a POSITIVE peer-model report spends the window.
		if loaded := a.loadedRuntimeKey(card); loaded != "" && loaded != rec.model && loaded != a.residentModelOf(card) {
			delete(byUnit, unit)
			a.leaseEvent(card, nil, "restart_departed",
				sprintf("restart_pending window closed: unit %s reported a peer model %q loaded", unit, loaded),
				"", "INV-arbiter-5")
			continue
		}
		// THE SAME-MODEL PASS (the gate's one exclusion): the demand names the
		// restarting unit's own model — the resident's own work (the coder's next
		// job) passes to the warm adopt, never held. A unit-less borrower
		// (req.Unit == "") is never the restarting model's own work and stands like
		// every other model-changing demand (the flip belt's law).
		//
		// The comparison is against the demand's OWN unit, NOT laneUnit: a managed
		// demand on a card with a configured resident collapses to the resident in
		// laneUnit (resident_flip.go — the lane rule), which would make EVERY managed
		// demand look same-model and never read the window. The demand's own unit is
		// the model it asks to RUN; the flipping machinery's stopTarget/laneUnit reads
		// stay theirs (the diff must not touch the flip path — the review's own rule).
		if req.Unit != "" && req.Unit == rec.model {
			continue
		}
		return rec, rec.at.Add(restartWindowTTL).Sub(now)
	}
	if len(byUnit) == 0 {
		delete(a.restartWindows, card)
	}
	return restartWindow{}, 0
}

// residentModelOf is the card's configured resident model key ("" on an ungoverned
// card — the gate then treats every window as foreign).
func (a *Arbiter) residentModelOf(card string) string {
	if c, ok := a.reg.Card(card); ok {
		return c.ResidentModelKey()
	}
	return ""
}

// RestartPendingWindow reports whether a restart window stands on the card that the
// request (a model-changing demand) must not cross — the exported read for the
// demand handler and any display path that must see the hold. It is the gate's own
// read (one definition); the grant path calls restartPending under a.mu, this
// answers under the same lock for callers outside the decision.
func (a *Arbiter) RestartPendingWindow(card string, unit string, now time.Time) (bool, int64) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	rec, _ := a.restartPending(card, Request{Card: card, Unit: unit}, now)
	if rec.at.IsZero() {
		return false, 0
	}
	return true, rec.epoch
}
