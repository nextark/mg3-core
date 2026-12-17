package arbiter

import (
	"log"
	"time"
)

// Every yield is provable from the journal. A renewal that tells its holder to
// yield is a decision the holder acts on at its next job boundary; until
// 2026-11-11 only an external holder's first boundary advice left a line
// (`external_yield_advised`), a managed holder's none at all, and the one
// managed path that did log (the sessionless tie) logged on every heartbeat.
// On 2026-11-10 whether the reviewer's lease had been told to yield to the P1
// render could only be inferred from the boundary drains.

// tracef writes one lease-event trace line.
func (a *Arbiter) tracef(format string, args ...any) {
	if a.logf != nil {
		a.logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// noteYieldAdvised logs the yield a renewal reports, once per change of
// (job, reason, demand owner) on that lease: a heartbeat that repeats the same
// advice is not news. The renewal that reports no yield forgets the lease
// (forgetYield), so the next advice is a change again.
func (a *Arbiter) noteYieldAdvised(card string, h *holder, job, reason string, demand waitClaim, heldSince, now time.Time) {
	sig := job + "|" + reason + "|" + demand.OwnerID
	last, known := a.yieldNoted[h.id]
	if known && last == sig {
		return
	}
	if a.yieldNoted == nil {
		a.yieldNoted = map[string]string{}
	}
	if !known {
		// Bounded: an entry outlives its lease only until the next new one
		// (a reaped or re-granted row never renews again to clear its own).
		for owner := range a.yieldNoted {
			if _, ok, err := a.store.ownerState(owner); err == nil && !ok {
				delete(a.yieldNoted, owner)
			}
		}
	}
	a.yieldNoted[h.id] = sig
	held := 0.0
	if !heldSince.IsZero() {
		held = now.Sub(heldSince).Seconds()
	}
	a.tracef("lease_event card=%s owner=%s role=%q priority=%d event=yield_advised reason=%s job=%s demand_owner=%s demand_priority=%d demand_unit=%q demand_wait_secs=%d held_secs=%.0f inv=INV-arbiter-3",
		card, h.id, h.role, h.priority, reason, job, demand.OwnerID, demand.Priority, demand.Unit,
		demandAgeAt(demand.WaitStart, now), held)
}

// forgetYield drops a lease's last reported yield: its renewal reported none,
// or the lease ended.
func (a *Arbiter) forgetYield(owner string) {
	delete(a.yieldNoted, owner)
}
