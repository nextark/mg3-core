package arbiter

import "time"

// The host's turn: the band wait window across the host-RAM exclusion
// (CO-66, docs/contracts/arbiter.md "Who gets the card").
//
// An excluded admission (an excluded runtime) is refused while an external lease lives on
// ANY card (INV-arbiter-12), but an external holder's boundary weighs its own
// card's claims (boundaryDemand) and, across the host lock, stronger excluded
// claims only (hostLockYield). On 2026-11-12 04:01-04:42 one `excluded_runtime-persona-m` P2
// job was refused 307 times on the card-2 while persona_a's P2 batch held the card-1
// on one lease and took each next job with no gap; Persona-m cancelled it starved.
//
// So an excluded claim on any card is weighed against an external holder the
// way a claim on its own card is: a stronger one at once (hostLockYield), an
// equal one past its band's wait window at the holder's job boundary
// (hostBoundaryDemand). Nothing external then takes a card for a new job past
// such a claim (hostTurnBars), or the host would go straight back to the batch
// it was owed by. A weaker claim is not promoted: the bound lifts equal waits.

// excludedClaimOwed reports whether an external requester at priority owes the
// host to a standing excluded claim: a stronger one, or an equal one past the
// band wait window (claimStarved, from its original arrival).
func (a *Arbiter) excludedClaimOwed(c waitClaim, priority int, now time.Time) bool {
	if c.Withdrawn || !a.isExcluded(c.Unit) {
		return false
	}
	return higherPriority(c.Priority, priority) || (c.Priority == priority && a.claimStarved(c, now))
}

// owedExcludedClaim returns the strongest excluded claim on any card, of
// another requester than owner, that an external requester at priority owes the
// host to. An unreadable card's claims are no demand (a renewal never yields,
// and a request is never refused, on a guess).
func (a *Arbiter) owedExcludedClaim(owner string, priority int, now time.Time) (waitClaim, bool) {
	var best waitClaim
	found := false
	for _, card := range a.cards {
		c, ok := a.claimAgainst(card, owner, now, func(c waitClaim) bool {
			return a.excludedClaimOwed(c, priority, now)
		})
		if ok && (!found || c.Priority < best.Priority) {
			best, found = c, true
		}
	}
	return best, found
}

// hostBoundaryDemand returns the excluded claim an EXTERNAL holder owes the
// host to at its job boundary (a renewal naming a new job, or one job ridden
// past the turn bound): renew.go reads it after its own card's boundaryDemand.
//
// Under the ledger (INV-arbiter-13) a DECLARED holder owes it only when its
// release makes the claim fit (ramYieldOwed): otherwise its yield frees nothing
// the claim waits for.
func (a *Arbiter) hostBoundaryDemand(h *holder, now time.Time) (waitClaim, bool) {
	if h.role != "" {
		return waitClaim{}, false
	}
	c, ok := a.owedExcludedClaim(h.id, h.priority, now)
	if !ok || !a.ledgerWeighs(h, c) {
		return c, ok
	}
	if a.ramYieldOwed(a.buildLedger(now), a.servingCard(c.Unit), c, h) {
		return c, true
	}
	return waitClaim{}, false
}

// hostTurnBars reports the excluded claim that bars an EXTERNAL request from
// taking a card for a new job. A resume of the requester's own job on its own
// row (or a request naming no job, which can start nothing) is the idempotent
// re-acquire and is never barred (handoffRefusal's rule).
func (a *Arbiter) hostTurnBars(req Request, now time.Time) (waitClaim, bool) {
	row, own, err := a.store.ownerState(req.Owner)
	if err == nil && own && (req.JobID == "" || req.JobID == row.jobID) {
		return waitClaim{}, false
	}
	return a.owedExcludedClaim(req.Owner, req.Priority, now)
}
