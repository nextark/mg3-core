package arbiter

import "time"

// Inside a priority band the card stays with the batch it is running.
//
// Operator 2026-11-11, same priority, arrivals an excluded runtime, an excluded runtime, Persona-A, an excluded runtime,
// Persona-A, an excluded runtime: "STILL NO FIFO - always group the loaded model of same
// prio"; "We NEVER wanna have FIFO causing ABABABAB queue processing ... The
// only exception would be coder ... coder p1 can interrupt a batch". Until
// then each side finished one job and yielded to the other's equal claim, and
// two queues at one priority alternated, a model load at every switch.
//
// The rules of a band, in one place:
//   - a strictly stronger claim always wins at the job boundary (renew.go);
//   - a coder turn's claim wins the tie at the job boundary (coderClaim);
//   - any other equal claim waits for the batch, until it has waited its
//     band's window (claimStarved, docs/QUEUE_PLAN.md R2-R4).

// claimStarved reports whether a claim has waited its band's wait window
// W(c.Priority) (config's BandWaitSecs, the queue's INV-queue-6), counted
// from its ORIGINAL arrival (created_at; a refresh never moves it). No
// arrival time reads false: a wait is never promoted on a guess. A claim that
// went quiet past the freshness window was purged, and its arrival with it.
func (a *Arbiter) claimStarved(c waitClaim, now time.Time) bool {
	if c.CreatedAt.IsZero() {
		return false
	}
	return now.Sub(c.CreatedAt) >= time.Duration(a.reg.BandWaitSecs(c.Priority))*time.Second
}

// externalClaimStarved is claimStarved for an EXTERNAL claim weighed against
// MANAGED work of its band: an external claim at band 1 is never starved
// against managed band-1 work (operator 2026-11-25: "P1 LLM always beats
// Persona-A", docs/QUEUE_PLAN.md A.3).
func (a *Arbiter) externalClaimStarved(c waitClaim, now time.Time) bool {
	return c.Priority != 1 && a.claimStarved(c, now)
}

// coderClaim reports whether a waiting claim is a coder turn's: a managed
// claim whose job carries a conversation session (coderturn.go).
func (a *Arbiter) coderClaim(c waitClaim) bool {
	return c.Unit != "" && a.managedGrace(c.JobID)
}

// boundaryDemand returns the equal-priority claim an EXTERNAL holder owes the
// card to at its job boundary: a coder turn's, or one that has waited its
// band's window. Every other equal claim waits for the batch (the 2026-11-01 "it
// finishes job and yields to same prio", amended 2026-11-11 for work that is
// not a coder turn). The holder's own requester's claims are its batch
// (requester.go).
func (a *Arbiter) boundaryDemand(card, holder string, priority int, now time.Time) (waitClaim, bool) {
	return a.claimAgainst(card, holder, now, func(c waitClaim) bool {
		return c.Priority == priority && (a.coderClaim(c) || a.claimStarved(c, now))
	})
}

// requestStarved reports whether what a request asks for has waited its
// band's window on this card: the requester's own claim for that job, or
// the queue's claim for it (the queue publishes one per queued job,
// queuedemand.go).
func (a *Arbiter) requestStarved(req Request, now time.Time) bool {
	claims, err := a.store.waitClaimsView(req.Card, now, a.claimFresh(req.Card))
	if err != nil {
		return false
	}
	for _, c := range claims {
		if c.Withdrawn || c.JobID != req.JobID {
			continue
		}
		own := c.OwnerID == req.Owner
		queues := req.JobID != "" && c.Unit != ""
		if (own || queues) && a.claimStarved(c, now) {
			return true
		}
	}
	return false
}
