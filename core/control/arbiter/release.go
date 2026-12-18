package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// restoreStart mints the release-side RESTORE decision record (INV-arbiter-5):
// a start record claiming no job — the wire's documented on-demand resident
// load form ("an on-demand resident load claims none and the entry/runtime
// pair identifies the record", wire/runtimegrant.go) — for the entry's
// resident runtime. It is what "the release-side restore rides" the
// lease-ending decision with: the execution plane actuates it by
// materializing the resident (the original `start_unit` half).
func (a *Arbiter) restoreStart(card, leaseID string, now time.Time) *wire.RuntimeGrant {
	// THE CARD LOCK'S RESTORE SUPPRESSION (the card-lock design note point 5 /
	// R4c): while a lock stands whose pinned unit is NOT the card's resident, a
	// restore of the resident would flip the locked model out — so no restore
	// START is minted. The lock creates no new restore debt (its out-of-band
	// actuation is the CLI's); it only gates pre-existing debt, which stays owed
	// and fires at the next sweep after the unlock. Under a.mu (cardLocked's
	// contract).
	if a.cardLockRestoreBlocked(card) {
		return nil
	}
	c, ok := a.reg.Card(card)
	if !ok {
		return nil
	}
	// A record the registry cannot mint rides one named journal line (Reviewer
	// blocker 4); the release's outcome is unchanged.
	g, why := a.runtimeGrant(card, c.ResidentModelKey(), wire.RuntimeDecisionStart, leaseID, "",
		now.Add(time.Duration(restoreActuationWindowSecs)*time.Second), nil)
	if g == nil {
		a.leaseEvent(card, &holder{id: leaseID}, "runtime_record_invalid", why, leaseID, "INV-arbiter-4")
	}
	return g
}

// restoreActuationWindowSecs is the restore record's live window: the plane
// consumes it the moment it arrives (the on-demand resident load); the window
// only bounds a record the transport never delivered.
const restoreActuationWindowSecs = 120

// Release returns the requester's own lease. A provably-dead holder is restored
// immediately (INV-arbiter-5/8): the dead row is reaped and the flip hold is
// skipped. A live holder defers the restore and preserves the flip-hold anchor
// so a fresh grant is barred until the hold unlocks (INV-arbiter-5). It is the
// lease release API; the control plane and the tests/contracts/arbiter suite
// drive it through this public surface.
//
// Release is also the borrower's CANCEL while waiting (INV-arbiter-11 "borrowers
// ... withdraw on cancel"): the (client, job) waiting claim is withdrawn here
// REGARDLESS of the owner's lease state — the counted demand row's owner always
// carries a lease row (its live owner proof is lease activity), so keying the
// withdrawal on "no lease row" left exactly that demand unwithdrawable. The
// withdrawal is terminal for the (client, job) claim — it disappears from every
// demand view, never resurrects, and a live PID alone cannot keep it alive. It
// never ends the owner's LEASE: a job's demand canceling is not its owner's
// lease ending, and the (client, job) key is what distinguishes the two.
// Release is the release entry point (one lock per decision — the core's
// serialization); the decision body is `release` so ReleaseJob's session walk
// shares the lock without re-entering it.
func (a *Arbiter) Release(req Request) Result {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	return a.release(req)
}

func (a *Arbiter) release(req Request) Result {
	// The wire release addresses the lease by its identity alone
	// (shared/spec/lease.json's ReleaseRequest governs {action, lease_id}: no
	// card, no job), so an empty Card resolves to the lease identity's OWN
	// recorded card (INV-arbiter-10: the row's card binding is the card-local
	// truth). No row means nothing is held to release — the named "nothing is
	// held" refusal below, never a guess at a card. The per-(client, job)
	// waiting-claim cancel is the in-process surface (Request.Card + JobID);
	// the wire body governs no job key, so a card-less release cancels nothing
	// it cannot address.
	// The owner row is read ONCE for the whole decision : the card-less
	// path resolves the card from it (INV-arbiter-10) and the release decision
	// below weighs it. No owner-row write happens between the two uses (only
	// the claim withdrawal at withdrawClaim), so one read answers both — the
	// old code re-read the same row at the decision's head and again after the
	// withdrawal.
	row, existed, err := a.store.ownerState(req.Owner)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store read failed: %v", err))}
	}
	if req.Card == "" {
		if !existed {
			return Result{State: refusalKindNotReady, Refusal: refuse(req, "no lease is held to release")}
		}
		req.Card = row.cardID
	}
	bounds, ok := a.reg.CardArbiterBounds(req.Card)
	if !ok {
		// INV-arbiter-7/10: an unknown card fences — it never guesses.
		return Result{State: refusalKindNoCard, RetryAfter: retryUnknownCardSecs * time.Second}
	}

	// INV-arbiter-11: the (client, job) withdrawal branch — lease state or
	// not. Only the request's own matching claim is withdrawn (a withdrawal,
	// like a grant, applies to its own (client, job) and nothing else).
	claimLive, err := a.withdrawClaim(req.Card, req.Owner, req.JobID)
	if err != nil {
		// Fail closed (failures.md Root 4/11): the claim is still standing
		// demand until the withdrawal lands; report the failed durable write
		// instead of pretending the cancel took effect.
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not withdrawn: %v", err))}
	}

	// The lease release applies to the owner's lease ON THIS CARD for the
	// lease's own identity (its in-flight job, or a release naming no job).
	// A request naming a different job is that job's cancel — it never ends
	// the owner's lease — and a release naming another card never reaps or
	// moves its row (INV-arbiter-10: card-local).
	if !existed || row.cardID != req.Card || (req.JobID != "" && req.JobID != row.jobID) {
		if claimLive {
			return Result{State: "released", LeaseID: req.Owner, Refusal: refuse(req, "waiting claim withdrawn on cancel")}
		}
		// INV-arbiter-9: there is no lease and no waiting claim to release.
		return Result{State: refusalKindNotReady, Refusal: refuse(req, "no lease is held to release")}
	}

	now := a.now()
	checker := a.checkerFor(req.Card)
	h := holderFromRow(row, req.Card, a.liveness, a.hostram, now)
	moreGap := false // the more-gap hold was armed at this release (the rule is batch_gap, not batch_done)
	// The flip cool-off's hot-model evidence: releasing a resident-unit lease
	// is the end of model demand — its activity window starts here. The
	// INTERACTIVITY gate applies at this call
	// site: only an INTERACTIVE (coder/session) turn notes the evidence; a
	// batch job's end notes nothing, so the card goes to the best waiter at
	// once (unknown is batch — coderturn.go).
	if a.managedGrace(h.jobID) {
		a.noteResidentActivity(req.Card, h.role, h.jobID, h.priority, now)
	}
	// THE BATCH MORE-GAP: the release of the
	// job whose LATEST hint for its model said more: true arms the model's gap
	// hold (the card keeps the model loaded for at most the card's
	// batch_gap_secs against a strictly weaker waiter); a release of a model
	// whose latest hint was not more clears its entry (R2 applies at the
	// boundary: the card goes to the best waiter at once).
	if lane := a.laneUnit(req.Card, h.role); lane != "" {
		if a.batchMoreReq[req.Card] != nil && a.batchMoreReq[req.Card][lane] {
			a.noteBatchMore(req.Card, lane, h.priority, now)
			moreGap = true
		} else {
			a.clearBatchMore(req.Card, lane)
		}
	}
	a.forgetYield(h.id) // the lease ends here: its next grant's advice is news
	boundary := a.boundarySince[h.id]
	// THE BATCH-LEAVER MARK (R2): a batch
	// leaver (its last job batch, its model's queue empty) leaves the card's
	// warm-hold timers (the release-side flip-hold defer below, the restore
	// grace in takePendingRestore) off its handoff: the batch's end is known,
	// so the card goes to the best waiter at once. The mark is set here, at
	// the release (live or dead-reap), and cleared by the card's next grant
	// (applyGrant) — the switch is complete.
	leaver := a.batchLeaverFree(req.Card, h, now)
	if leaver && !moreGap {
		a.noteBatchLeaver(req.Card, h.id)
	}
	// Item 6: the release's own journal line names
	// the rule that governs this handoff — release=batch_gap when the more-gap
	// hold was just armed (the model stays loaded for at most the gap, against
	// a strictly weaker waiter), release=batch_done when the leaver's warm
	// holds are off (the card goes to the best waiter at once), else
	// release=interactive_hold (the model's next request is expected; the
	// warm holds stand). Without it nobody can read afterwards why a card
	// waited — or was told to.
	rule := a.releaseRule(req.Card)
	if moreGap {
		rule = "release=batch_gap"
	}
	a.leaseEvent(req.Card, h, "release", rule, req.Owner, "core/control/arbiter/PLAN.md D19(5) (batch_gap naming) / D20 (batch-leaver mark)")

	// INV-arbiter-5/8: a release whose holder is provably dead restores
	// immediately, reaping the dead row and skipping the flip hold.
	if h.isDead(checker, now, bounds.HeartbeatTimeout) {
		a.forgetBoundary(h.id)
		a.leaseEvent(req.Card, h, "reap", "release_of_dead_holder", req.Owner, "INV-arbiter-8")
		_ = a.store.delete(h.id)
		a.noteHoldEnded(req.Card)
		a.clearFlipAnchor(req.Card)
		// THE CARD LOCK'S RESTORE SUPPRESSION on the immediate path: a non-
		// resident lock makes restoreStart return nil, so an immediate restore
		// here would DROP the owed debt — the answer would be Restore:"immediate"
		// with no record and no pending debt, breaking the card-lock design note's
		// point 5 ("the suppressed debt stays owed and fires after the unlock").
		// The lock-suppressed case is therefore an OWED case too: restoreOwed
		// records the debt (notePendingRestore, when the holder carried a flip
		// anchor) and ships the stop marker, and the debt fires at the next sweep
		// after the unlock — exactly as takePendingRestore's suppression keeps it
		// pending.
		if a.demandPressure(req.Card, now) || a.cardLockRestoreBlocked(req.Card) {
			return a.restoreOwed(req, h, h.start, rule)
		}
		return Result{State: "released", Restore: "immediate", Refusal: refuse(req, "provably-dead holder restored immediately"),
			// The release-side restore rides the lease-ending decision
			// record (wire/runtimegrant.go): a start claiming no job — the
			// on-demand resident load form — for the entry's resident
			// runtime. The execution plane actuates it (materialize the
			// resident), the original `start_unit` half.
			Grant: a.restoreStart(req.Card, h.id, now),
			// Item 6: the regime that governed this handoff (the release
			// line above names the same rule for the journal).
			Rule: rule,
		}
	}

	// INV-arbiter-5: the live release is the restore-or-defer decision (the the original restore_or_defer): `held = (flip_ts or acquired_ts)
	// within FLIP_MIN_HOLD_SECS` — a fresh lease defers its restore behind
	// the minimum hold (the anti-thrash: a borrower loop cannot make the
	// resident flap) and the released row is the durable restore debt.
	// Resident-demand pressure and an elapsed hold unlock the restore NOW:
	// it mints the end-of-lease marker the release-side restore rides
	// (wire/runtimegrant.go — the stop record of a lease-ending release, zero
	// expiry) and the execution plane actuates it as the resident ensure.
	// A deferred release mints nothing.
	h.released = true
	if moreGap {
		h.flipHoldUntil = now.Add(a.cardBatchGap(req.Card))
	}
	if err := a.store.insert(h, req.Card); err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
	}
	a.forgetBoundary(h.id)
	// THE STANDARD HAND-OFF WAIT (operator 2026-12-14, the rank ruling): the
	// card's keep-warm grace is carried across the release of a holder that was
	// NOT yielded away — managed AND persona_a alike (the rank model removed the
	// managed-only gate: a persona_a flux release carries the window too, so a lower
	// band cannot steal the card the moment a persona_a job ends). A yielded holder
	// (the idle-flip already gave the card to its waiter) and a BATCH LEAVER (its
	// end is known, 2026-11-26: the card goes to the best waiter at once) carry no
	// grace. The released holder's RANK rides the carry so the acquire decision
	// weighs the requester against it (llmbatch.go releaseGraceHolds): a strictly
	// weaker rank waits the window; a strictly stronger, an equal managed, the
	// loaded runtime's own work, and the one exception (an equal P1 persona_a vs a
	// P1 LLM) take the card at once.
	//
	// THE P0 ROOT LANE (operator 2026-12-14, docs/design/GRACE.md §3.1): a release of
	// the OPERATOR's P0 turn (h.priority == 0, rank 0) arms the card's root-lane
	// keep-warm hold instead (rootLaneHoldUntil, decision.go acquireInner):
	// inside the window the card stays warm for the operator's follow-up and
	// nobody else takes it. The rank carry below is SKIPPED for this release:
	// rank 0 is never weaker than anyone, so the persona_a carry after a P0 release
	// is inert anyway — the root window REPLACES it, stricter and longer.
	if !row.released && !h.yielded && !leaver {
		if h.priority == 0 {
			start := boundary
			if start.IsZero() {
				start = now
			}
			if a.rootLaneHoldUntil == nil {
				a.rootLaneHoldUntil = make(map[string]time.Time)
			}
			a.rootLaneHoldUntil[req.Card] = start.Add(a.cardRootLaneHold(req.Card))
		} else {
			a.keepReleasedExternalGrace(req.Card, holderRank(h.role, h.priority), boundary, now)
		}
	}
	a.noteHoldEnded(req.Card)
	anchor := h.flipAnchorTS
	if anchor.IsZero() {
		anchor = h.start // the original's flip_ts-or-acquired_ts anchor
	}
	held := now.Sub(anchor) < time.Duration(a.cardFlipHold(req.Card))*time.Second
	if moreGap {
		held = true
	}
	// THE BATCH-LEAVER RULE (R2): a BATCH
	// holder whose model has no queued work (the batchLeaver mark, set above at
	// this release) does not defer the switch behind the flip hold — the hold's
	// "a flip should stick" assumes the model's next request is coming, and a
	// batch's end is known. The card goes to the best waiter at once; a coder
	// turn, or a batch holder whose model still has queued work, defers as
	// before.
	if held && a.batchLeaver[req.Card] == "" {
		// The restore DEFERS behind the minimum hold (the original
		// restore_or_defer's `held`): the end-of-lease stop marker is the
		// record (the entry's runtime stays stopped — "the retired arbiter
		// never unloaded healthy idle residency at lease end"; here the
		// flip stopped it and the restore debt stays with the released
		// row). Resident-demand pressure unlocks through the acquire side
		// (flipHoldUnlocked → demandPressure → the waiting resident job's
		// own load restores).
		// An excluded peer is the exception: the host lock ends with this lease,
		// so its RAM must too. The stop carries a live window and is actuated;
		// the resident's restore still defers behind the hold.
		stopExpiry := time.Time{}
		if a.excludedPeerRuntime(req.Card, h.role) != "" {
			stopExpiry = now.Add(time.Duration(restoreActuationWindowSecs) * time.Second)
		}
		// The stop names the released holder's own runtime (its row
		// role — the lane it ran), never the resident by reflex: the
		// 2026-12-10 class (FINDINGS-card-a-flip-wedge). A record the
		// registry cannot mint rides one named journal line (Reviewer
		// blocker 4); the release's outcome is unchanged.
		stopGrant, why := a.runtimeGrant(req.Card, a.laneUnit(req.Card, h.role), wire.RuntimeDecisionStop, h.id, h.jobID, stopExpiry, nil)
		if stopGrant == nil {
			a.leaseEvent(req.Card, h, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
		}
		return Result{State: "released", Restore: "deferred", Refusal: refuse(req, "restore deferred until the flip-hold unlocks"),
			Grant: stopGrant,
			// Item 6: the rule the release's journal line named: the
			// more-gap (release=batch_gap) when this release armed it, else
			// the interactive regime (a batch leaver's release never defers
			// — the mark above skips this branch).
			Rule: rule,
		}
	}
	// A card an excluded runtime holds besides its own, or is about to, does
	// not restore here: the restore is owed and waits for the card to be
	// released (takePendingRestore's held gate, heldcards.go).
	if a.heldCardHolder(req.Card, now) != "" || a.heldCardWanted(req.Card, now) {
		a.notePendingRestore(req.Card, h.id, anchor)
		// A record the registry cannot mint rides one named journal line
		// (Reviewer blocker 4); the release's outcome is unchanged.
		stopGrant, why := a.runtimeGrant(req.Card, a.laneUnit(req.Card, h.role), wire.RuntimeDecisionStop, h.id, h.jobID, time.Time{}, nil)
		if stopGrant == nil {
			a.leaseEvent(req.Card, h, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
		}
		return Result{State: "released", Restore: "deferred", Refusal: refuse(req, "restore owed: the card is held for a host-RAM exclusion"),
			Grant: stopGrant,
		}
	}
	// THE CARD LOCK'S RESTORE SUPPRESSION on the immediate path: a non-resident
	// lock makes restoreStart return nil, so an immediate restore here would DROP
	// the owed debt. As in the dead-holder branch above, a lock-suppressed restore
	// is an OWED case: restoreOwed records the debt and ships the stop marker; it
	// fires at the next sweep after the unlock (the card-lock design note's
	// point 5).
	if a.demandPressure(req.Card, now) || a.cardLockRestoreBlocked(req.Card) {
		return a.restoreOwed(req, h, anchor, rule)
	}
	// The restore re-arms the flip window (the original's `_mark_flip(
	// "to_resident")` — "either unlock re-arms the window").
	a.noteRestore(req.Card)
	return Result{State: "released", Restore: "immediate", Refusal: refuse(req, "the release restores the resident"),
		// The release-side restore rides the lease-ending decision record:
		// the on-demand resident load (a start claiming no job) the plane
		// actuates as the resident ensure.
		Grant: a.restoreStart(req.Card, h.id, now),
		// Item 6: the regime that governed this handoff (batch leaver: no
		// warm hold stood — the card goes to the best waiter at once;
		// otherwise the interactive turn's warm holds stand).
		Rule: rule,
	}
}

// restoreOwed is a release's answer while a claim waits for the card: the
// resident's restore START is owed and waits (PLAN D11/F9, the rule
// takePendingRestore already keeps). The waiter is about to take the card, so
// a restore shipped now is a load its flip stops half way — a batch leaver's
// release started the resident under a standing render claim and the claim's
// next ask stopped it two seconds later (2026-12-01; the leaver mark skips
// the flip-hold defer that used to cover this). The debt ships once the card
// is free and unclaimed; a waiter that wants the resident loads it by its own
// grant.
func (a *Arbiter) restoreOwed(req Request, h *holder, anchor time.Time, rule string) Result {
	a.notePendingRestore(req.Card, h.id, anchor)
	// A record the registry cannot mint rides one named journal line (Reviewer
	// blocker 4); the release's outcome is unchanged.
	stopGrant, why := a.runtimeGrant(req.Card, a.laneUnit(req.Card, h.role), wire.RuntimeDecisionStop, h.id, h.jobID, time.Time{}, nil)
	if stopGrant == nil {
		a.leaseEvent(req.Card, h, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
	}
	return Result{State: "released", Restore: "deferred", Refusal: refuse(req, "restore owed: a claim is waiting for the card"),
		Grant: stopGrant,
		Rule:  rule,
	}
}

// clearFlipAnchor drops any flip tracker on card so a dead-holder release does
// not leave a stale anchor to bar future grants (INV-arbiter-5).
func (a *Arbiter) clearFlipAnchor(card string) {
	if ft := a.flips[card]; ft != nil {
		ft.reset()
	}
}

// ReleaseJob is the queue's job-terminal seam (composition wires
// queue.Options.OnTerminal to this): it ends the LEASES a finished job left
// behind, and nothing else. Lease lifetime is owned by the lease's ACTOR — the
// warm-park standing lease holds one lease per entry ACROSS jobs, so a job
// finishing is not its lease ending (lane-a D5, the 2026-11-01 live anomaly:
// a terminal event released the actor's warm-parked standing lease mid-stream
// and the renewal re-animated the released row). A row is therefore released
// here ONLY when its holder is provably dead (INV-arbiter-8: the recorded
// identity is gone/reused, or renewal is stale past the heartbeat bound) —
// the lease left behind by a dead or departed actor at job end (the 2026-10-29
// chat-lane zombie's remaining duty). A live, heartbeating owner keeps its
// standing lease and releases it at its own job/park boundary; its TTL,
// abandoned-idle and dead-reap bounds stay the backstop (INV-arbiter-8/9).
// It reuses Release, so the flip restore and host-RAM lock life stay exactly
// as the explicit release path defines them. One lock for the whole walk; the
// per-row release is the unexported decision body (never the locked entry
// point — no re-entry).
func (a *Arbiter) ReleaseJob(jobID string) {
	if jobID == "" {
		return
	}
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	for _, card := range a.cards {
		bounds, ok := a.reg.CardArbiterBounds(card)
		if !ok {
			continue
		}
		now := a.now()
		checker := a.checkerFor(card)
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			continue
		}
		for _, r := range rows {
			if r.jobID != jobID || r.released {
				continue
			}
			// The lifetime-ownership rule (lane-a D5's invariant core): a job
			// finishing must never release a lease the actor still owns for
			// the warm window. The actor's ownership is exactly INV-arbiter-8's
			// liveness — a verified live identity still renewing. Provably-
			// dead rows fall through to the release body, whose isDead branch
			// reaps them immediately (INV-arbiter-5/8).
			h := holderFromRow(r, card, a.liveness, a.hostram, now)
			if !h.isDead(checker, now, bounds.HeartbeatTimeout) {
				// The stop-aware exception (ROW L52): the arbiter's own stop of
				// the row's unit ended the lease's raison d'être, so a LIVE row
				// of the stopped unit releases at its job's terminal too. The
				// release body withdraws the (client, job) claim and ends the
				// hold, so the card is grantable to the waiter at once.
				if !a.stoppedUnit(card, r.role, now) {
					continue
				}
			}
			_ = a.release(Request{Card: r.cardID, Owner: r.ownerID, Priority: r.priority, JobID: r.jobID})
		}
	}
}

// ReleaseRootLaneHold ends a card's standing P0 root-lane hold and reports
// whether one stood. It is the EXPORTED seam the operator's explicit early-
// release verb wires (the verb's gateway wiring is a follow-up; until then the
// hold ends early at the operator's next P0 grant or lapses at its window).
// One lock for the decision (the core's serialization); a no-op when no hold
// stands (idempotent).
func (a *Arbiter) ReleaseRootLaneHold(card string) bool {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	if _, ok := a.rootLaneHoldUntil[card]; !ok {
		return false
	}
	delete(a.rootLaneHoldUntil, card)
	return true
}

// ensure wire is referenced for the refusal vocabulary.
var _ = wire.Refusal{}
