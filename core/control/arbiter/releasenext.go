package arbiter

import "github.com/nextark/mg3-core/core/wire"

// A release that names the releaser's next job.
//
// An external requester takes one lease per job. Between two of its jobs the
// card is free and nothing of its queue stands on it (store samples
// 2026-11-11: its next acquire came about 2 s after the release), so the
// batch rules had nothing to read and the next equal queue job could take the
// card in the gap. "I am releasing, and my next job for this card is this"
// records that job's waiting claim in the SAME decision as the release: there
// is no moment at which the card is free and the batch invisible.
//
// The claim is exactly the one a refused acquire for that job would have
// recorded: unit-less, keyed (lease id, job id), standing for the freshness
// window after this assertion, its arrival kept across refreshes, consumed by
// its own grant, withdrawn by a release that names it.

// NextClaim is the job a releasing requester will ask for next on that card.
type NextClaim struct {
	// Owner is the lease id the requester will acquire with.
	Owner string
	// Priority is that job's priority (1-5).
	Priority int
	// JobID is that job's id, as its acquire will carry it ("" = none).
	JobID string
}

// Why a next claim was not recorded. A release never fails because of them.
const (
	NextLeaseIDInvalid  = "next_lease_id_invalid" // not one of the lease-id mints
	NextPriorityInvalid = "next_priority_invalid" // outside 1-5
	NextCardUnknown     = "next_card_unknown"     // the release names no governed card
	NextClaimWithdrawn  = "next_claim_withdrawn"  // that (lease, job) was withdrawn before
	NextNotDurable      = "next_not_durable"      // the claim's write failed
)

// ReleaseWithNext releases req's lease exactly as Release does and, under the
// same lock, records next as a standing waiting claim on the lease's card. It
// returns the release's own Result unchanged and "" when the claim stands, or
// the named reason it does not.
func (a *Arbiter) ReleaseWithNext(req Request, next NextClaim) (Result, string) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	// The card is the lease's own when the release names none (the wire
	// release addresses a lease by its identity): read it before the release.
	card := req.Card
	if card == "" {
		if row, ok, err := a.store.ownerState(req.Owner); err == nil && ok {
			card = row.cardID
		}
	}
	// The next job's claim is recorded BEFORE the release decides: the claim
	// is what tells the release that a waiter is about to take the card (the
	// owed restore then waits, restoreOwed). Recorded after it, the release
	// never saw the releaser's own next job.
	why := a.recordNext(card, next)
	return a.release(req), why
}

func (a *Arbiter) recordNext(card string, next NextClaim) string {
	if _, ok := a.reg.CardArbiterBounds(card); !ok {
		return NextCardUnknown
	}
	if !wire.ValidLeaseMint(next.Owner) {
		return NextLeaseIDInvalid
	}
	if wire.ValidateLeasePriority(next.Priority) != nil {
		return NextPriorityInvalid
	}
	now := a.now()
	id := claimID(next.Owner, next.JobID)
	if err := a.store.insertClaim(card, waitClaim{
		ClaimID: id, OwnerID: next.Owner, ClientID: next.Owner, JobID: next.JobID,
		Priority: next.Priority, CreatedAt: now, WaitStart: now,
	}); err != nil {
		return NextNotDurable
	}
	// The guarded upsert never resurrects a withdrawn claim (INV-arbiter-11):
	// say so instead of answering "recorded" for a claim that does not stand.
	standing, err := a.store.claimExists(card, id)
	if err != nil {
		return NextNotDurable
	}
	if !standing {
		return NextClaimWithdrawn
	}
	return ""
}
