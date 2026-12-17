package arbiter

// Queue-owned waiting demand (the original's signal_demand port).
//
// THE THE ORIGINAL: mg3's queue publishes its runnable demand on the card
// CONTINUOUSLY and independently of any acquire attempt —
// runtime_plane/core/services/queue/_lease_wait.py publish_demand ->
// gpu_arbiter.signal_demand(client, priority) -> _write_card_demand ->
// waiters.updated: ONE renewable row per (client, job), refreshed while the
// work waits (the row's ts renews; since_ts anchors the wait) and removed only
// when the work stops waiting. "Demand is a renewable waiting claim, not GPU
// ownership" (waiters.py) and "Release does not erase its claim, so a fast
// weaker actor cannot steal the handoff" (admission.py). The queue's own
// demand carries the QUEUE's live identity as its authority — it is not the
// exclusion class's typed row (INV-arbiter-12's live-owner proof belongs to
// lease-holder demand, recorddemand.go); its liveness is the queue's own
// refresh cadence.
//
// Live failure this port closes (2026-10-31): mg3's waiting claims were only
// written when an actor's Acquire reached the arbiter's refuse path — so a
// queued job whose entry busy-acked before acquiring (slot occupied) NEVER
// became demand, wait_claims sat empty, and persona_a's next P2 took the freed
// card-1 over a queued P1 at the render boundary.

// QueueDemand is one queued job's waiting demand for one card.
type QueueDemand struct {
	// Card is the registry card key the demand waits on.
	Card string
	// Owner is the queue's identity on that card (the claim's client key,
	// stable per queue entry — "queue:<entry>").
	Owner string
	// JobID is the queued job driving the demand.
	JobID string
	// Unit is the registered model key the job demands ("" = none named).
	Unit string
	// Priority is the job's admitted priority (1-5), carried unchanged.
	Priority int
}

// SignalQueueDemand lands or refreshes ONE queue-owned waiting claim. A repeat
// signal refreshes the claim's life (insertClaim's upsert retargets
// wait_start, the freshness clock) and its priority/unit; a withdrawn claim is
// never resurrected (INV-arbiter-11). Demand-only: it never grants and never
// runs an admission decision (recorddemand.go's law).
func (a *Arbiter) SignalQueueDemand(d QueueDemand) error {
	if _, ok := a.reg.Card(d.Card); !ok {
		return nil // not a registry card (a remote slot): no claim ledger
	}
	now := a.now()
	return a.store.insertClaim(d.Card, waitClaim{
		ClaimID:   claimID(d.Owner, d.JobID),
		OwnerID:   d.Owner,
		ClientID:  d.Owner,
		JobID:     d.JobID,
		Unit:      d.Unit,
		Priority:  d.Priority,
		CreatedAt: now,
		WaitStart: now, // refresh: the freshness clock retargets ("borrowers refresh while waiting")
	})
}

// WithdrawQueueDemand removes every claim of jobs that stopped waiting on card
// (the original's withdraw_demand -> waiters.without: the row is REMOVED — a
// renewable signal is not a borrower's withdrawal record, so a requeued job's
// demand comes alive again). A claim stands for a waiting job, whoever
// recorded it: the queue's own and the one a slot's refused acquire left under
// its lease for the same job (CO-66c, 2026-11-13: a job cancelled queued kept
// that claim until it lapsed five minutes later). It never ends a lease.
func (a *Arbiter) WithdrawQueueDemand(card string, jobIDs ...string) error {
	if _, ok := a.reg.Card(card); !ok {
		return nil // not a registry card (a remote slot): no claim ledger
	}
	for _, id := range jobIDs {
		if err := a.store.deleteJobClaims(card, id); err != nil {
			return err
		}
	}
	if len(jobIDs) > 0 {
		a.noteHoldEnded(card)
	}
	return nil
}
