package arbiter

import "time"

// The arbiter's OWN stop record (the queue-fixes design note): a claim whose unit the arbiter
// itself stopped (`arbiter_stop`) is released AT that stop, not left to outlive
// the failed run until a dead-reap.
//
// THE DEFECT (the row's 9 `reap reason=dead` lines since 12-13): the arbiter
// stops a unit; the unit's job's run fails; the actor's standing (warm-park)
// lease is STILL LIVE and renewing, so the job-terminal seam (ReleaseJob) spares
// it under D5's law (a job finishing must never release a lease its actor still
// owns for the warm window) and a strictly-stronger waiter is refused for the
// full park/idle window. The card is grantable ONLY at the abandoned-idle
// dead-reap (420 s) — the claim outlives the stop it was made for.
//
// THE FIX'S ARBITER HALF: the arbiter records its OWN stop of a unit (the mint
// sites below). The job-terminal seam (release.go ReleaseJob) consults that
// record: a finished job whose unit the arbiter STOPPED releases at its terminal
// WITHOUT the D5 isDead guard — the stop ended the lease's raison d'être (the
// actor ends it at its own job boundary, slot/boundary.go's no-park guard; the
// seam catches the row that boundary release missed). A finished job whose unit
// the arbiter did NOT stop keeps the isDead guard VERBATIM (D5: the plain failed
// run's warm-park lease stands — releasejob_test.go).
//
// THE KEY IS THE ARBITER'S OWN STOP, never "unit inactive" or "run failed"
// alone: a plain failed run with no arbiter stop keeps its warm-park lease.
//
// THE KEY SPACE IS ONE: the unit the stop NAMES — the same identity the wire
// grant carries (registry truth, INV-config-5, the 2026-12-10 wedge ruling).
// Every reachable mint names the stopped unit's OWN key, which is exactly the
// key the terminal seam reads (the row's recorded unit, r.role) and the next
// grant clears (req.Unit): the idle-flip mint's pre-clear reaps every
// non-competitor row before it, so its stop names the resident (or the loaded
// peer) — the unit whose row the seam must release; the stop-family mint names
// the surrendering row's own role; the held-card mint names the card's loaded
// runtime — the loaded-runtime row's own key (the excluded requester's own row
// is never keyed: its unit was not stopped, D5); the host-lock mint names the
// excluded unit itself. The review's F1 (2026-12-16) traced every mint against
// the read/clear key space: no reachable mint diverges.
//
// BOUNDED STATE (the same shape as idleSince/boundarySince): one entry per
// (card, unit). It is cleared at the unit's next grant on that card (the unit is
// loaded again — the stop is spent) and expires at stopRecordTTL so a stale
// record can never pin a job forever. All reads and writes are under a.mu (the
// arbiter's one lock) — no new lock.

// stopRecordTTL bounds how long a stop record stands without being spent. It
// is the stop's own actuation window plus margin: the record exists to catch a
// lease row the arbiter's stop left standing, and a stop the plane never actuated
// (or a unit reloaded past it) must not outlive the moment it described.
const stopRecordTTL = 10 * time.Minute

// stoppedUnitRecord is one (card, unit) the arbiter stopped: the grant that
// drove the stop and the moment it was minted (the TTL anchor).
type stoppedUnitRecord struct {
	grantID string
	jobID   string
	at      time.Time
}

// noteStoppedUnit records the arbiter's OWN stop of a unit (call at every
// RuntimeDecisionStop mint site, under a.mu). The record is the job-terminal
// seam's cue that the unit's lease's raison d'être ended at the stop.
func (a *Arbiter) noteStoppedUnit(card, unit, grantID, jobID string, now time.Time) {
	if card == "" || unit == "" {
		return
	}
	if a.stoppedUnits == nil {
		a.stoppedUnits = map[string]map[string]stoppedUnitRecord{}
	}
	byUnit := a.stoppedUnits[card]
	if byUnit == nil {
		byUnit = map[string]stoppedUnitRecord{}
		a.stoppedUnits[card] = byUnit
	}
	byUnit[unit] = stoppedUnitRecord{grantID: grantID, jobID: jobID, at: now}
}

// stoppedUnit reports whether the arbiter stopped `unit` on `card` and the stop
// is still standing (not expired). It is the job-terminal seam's one question.
func (a *Arbiter) stoppedUnit(card, unit string, now time.Time) bool {
	if a.stoppedUnits == nil {
		return false
	}
	rec, ok := a.stoppedUnits[card][unit]
	if !ok {
		return false
	}
	if !now.Before(rec.at.Add(stopRecordTTL)) {
		// The record lapsed: the stop is spent or was never actuated. Drop it
		// (bounded state — no entry outlives its purpose) and answer no.
		delete(a.stoppedUnits[card], unit)
		if len(a.stoppedUnits[card]) == 0 {
			delete(a.stoppedUnits, card)
		}
		return false
	}
	return true
}

// clearStoppedUnit drops the unit's stop record at the unit's next grant on that
// card (the unit is loaded again — the stop is spent). One entry per (card,
// unit); a clear of a record that never stood is a no-op.
func (a *Arbiter) clearStoppedUnit(card, unit string) {
	if a.stoppedUnits == nil {
		return
	}
	delete(a.stoppedUnits[card], unit)
	if len(a.stoppedUnits[card]) == 0 {
		delete(a.stoppedUnits, card)
	}
}
