package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Who a claim belongs to, when it is weighed against a holder.
//
// An external requester takes one lease per job, each under its own id of the
// reservation mint (gpu-<client>-<12hex>). The claim it keeps standing for its
// NEXT job is that requester's batch, never a competitor of the lease it holds
// now: it arms no yield against its own holder (operator 2026-11-11: "persona_a's
// queue must fully be inside the mg3 queue"; without this rule the queue it
// makes visible would yield its own running job at every boundary). It counts
// against everyone else, which is how the card stays with the batch.
//
// The rule is for a claim weighed against a HOLDER (the renewal's lookups). A
// claim weighed against a REQUEST (the waiter bar) keeps the owner rule:
// priority order holds inside one client too.

// requesterOf names the requester a lease id belongs to: the client of a
// reservation mint, else the id itself (a slot's UUID, the queue's entry key).
func requesterOf(owner string) string {
	if client := wire.LeaseMintClient(owner); client != "" {
		return "client:" + client
	}
	return owner
}

// sameRequester reports whether two lease ids belong to one requester.
func sameRequester(a, b string) bool {
	return a == b || requesterOf(a) == requesterOf(b)
}

// claimAgainst returns the first standing claim on card, in the waitlist's own
// order (priority, then wait), that ANOTHER requester holds against holder and
// that keep accepts. A claim that is not ready (claimReady) is skipped. An unreadable claim set is no demand (a renewal never
// yields on a guess).
func (a *Arbiter) claimAgainst(card, holder string, now time.Time, keep func(waitClaim) bool) (waitClaim, bool) {
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil {
		return waitClaim{}, false
	}
	for _, c := range claims {
		if c.Withdrawn || sameRequester(c.OwnerID, holder) {
			continue
		}
		// A two-card claim not ready for every card it needs owes nothing
		// (heldcards.go claimReady).
		if !a.claimReady(c, card, now) {
			continue
		}
		if keep(c) {
			return c, true
		}
	}
	return waitClaim{}, false
}
