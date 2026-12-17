package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Renew preserves the requester's own lease and refreshes its TTL within the
// INV-arbiter-9 bounds, reporting cooperative yield as soon as strictly-stronger
// same-card work waits (INV-arbiter-3, INV-arbiter-12). It is the lease renew
// API; the control plane and the tests/contracts/arbiter suite drive it through
// this public surface.
func (a *Arbiter) Renew(req Request) Result {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	if req.JobID != "" {
		// G2's activity source: a renewal/acquire naming its backed job is
		// observed GPU work (LeaseRenew.active_job_id — the slot actor's
		// activity clock reaching the arbiter over the lease wire). Work
		// clears the abandoned-idle countdown.
		a.noteWorkActivity(req.Owner)
	}

	// The wire renewal addresses the lease by its identity alone
	// (shared/spec/lease.json's RenewRequest governs no card key: the lease
	// identity addresses the lease), so an empty Card resolves to the lease
	// identity's OWN recorded card (INV-arbiter-10: the row's card binding is
	// the card-local truth). No row means nothing is held to renew — the named
	// owner_unproven below, never a guess at a card.
	// The owner row is read ONCE for the whole decision : the card-less
	// path resolves the card from it (INV-arbiter-10) and the renewal decision
	// below weighs it. No owner-row write or reap happens between the two uses
	// (only the registry bounds lookup and the phase check), so one read
	// answers both — the old code re-read the same row at the card resolution
	// and again at the decision's head.
	row, existed, err := a.store.ownerState(req.Owner)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store read failed: %v", err))}
	}
	if req.Card == "" {
		if !existed {
			return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "no lease is held to renew")}
		}
		req.Card = row.cardID
	}
	bounds, ok := a.reg.CardArbiterBounds(req.Card)
	if !ok {
		// INV-arbiter-7/10: an unknown card fences — it never guesses.
		return Result{State: refusalKindNoCard, RetryAfter: retryUnknownCardSecs * time.Second}
	}

	// INV-arbiter-1: the explicit phase is part of the owner's liveness
	// identity. A renewal that claims a phase other than the active one does
	// not assert a live lease (an empty claim is an in-process caller relying
	// on the row's recorded phase and is unchanged). The wire's RenewRequest
	// always carries the phase, so a live renewal claims "active".
	if req.LeasePhase != "" && req.LeasePhase != LeasePhaseActive {
		return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "the renewal does not claim the active lease phase")}
	}

	if !existed {
		// INV-arbiter-9: a renewal for an owner that never held a lease is
		// unproven — there is nothing to renew.
		return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "no lease is held to renew")}
	}
	// INV-arbiter-5: a RELEASED row persists only as the flip-hold anchor — it
	// is no longer a live lease ("a released row is a restore-debt anchor, not
	// a live lease"). A renewal must NEVER re-animate it: answering "renewed"
	// here re-anchored the TTL of a row its owner had already returned, so the
	// actor believed it still held the card while the status read showed no
	// lease (2026-11-01 live anomaly, lane-a D1). The named "nothing is held"
	// refusal is the owner's cue to re-acquire — a fresh grant mints a fresh
	// row (the idempotent re-acquire path, decision.go).
	if row.released {
		return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "the lease is released; nothing is held to renew")}
	}

	now := a.now()
	checker := a.checkerFor(req.Card)
	candidate := holderFromRow(row, req.Card, a.liveness, a.hostram, now)

	// INV-arbiter-1: a renewal re-verifies the owner's live identity this cycle.
	// An owner whose recorded identity is gone or was reused (owner_unproven),
	// or a foreign owner that cannot reconstruct its own row, is refused.
	if !candidate.liveNow(checker) {
		return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "the lease holder is not live")}
	}

	// INV-arbiter-9: refresh the TTL within bounds, resetting the grant start
	// (the lease's "last renewed") and persisting the renewed row.
	ttl := boundedTTL(req.TTLSeconds, bounds)
	candidate.start = now
	candidate.expiry = now.Add(time.Duration(ttl) * time.Second)
	candidate.lastHB = now
	candidate.phase = LeasePhaseActive
	if err := a.store.insert(candidate, req.Card); err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
	}

	// INV-queue-3/12: report cooperative yield to the renewing holder as soon
	// as strictly-stronger same-card work waits, carrying the demand's wait age
	// (INV-arbiter-11) and, for an excluded holder, the host-RAM priority.
	//
	// INV-queue-4: the comparison runs against the LEASE's admitted priority —
	// the priority the lease was executed with, read from its recorded row —
	// never a renew-time claim: the lease carries the admitted priority
	// unchanged, so a renewal cannot re-rank (promote) itself out of a yield
	// and a missing priority on the renew body cannot demote it to P0.
	// yield is the one shape a renewal reports a yield in, and the one place it
	// is logged (yieldlog.go: once per change, never per heartbeat).
	yield := func(reason string, demand waitClaim) Result {
		a.noteYieldAdvised(req.Card, candidate, req.JobID, reason, demand, row.createdAt, now)
		return Result{
			State:          "renewed",
			LeaseID:        req.Owner,
			TTLSeconds:     ttl,
			Yielded:        true,
			YieldPriority:  demand.Priority,
			YieldReason:    reason,
			DemandWaitSecs: demandAgeAt(demand.WaitStart, now),
		}
	}
	// Every claim weighed here is weighed against a HOLDER: the holder's own
	// requester's claims are its batch and arm no yield (requester.go).
	stronger := func(c waitClaim) bool { return higherPriority(c.Priority, candidate.priority) }
	if demand, ok := a.claimAgainst(req.Card, req.Owner, now, stronger); ok {
		reason := refusalKindHigherPriorityWaiter
		if candidate.isHostExcluded() {
			reason = "host_ram_priority"
		}
		return yield(reason, demand)
	}
	if demand, ok := a.hostLockYield(req.Owner, candidate, now); ok {
		return yield("host_ram_priority", demand)
	}
	// PLAN.md F3: a persisted idle-flip yield (decision.go's idle-flip rule) is
	// delivered to the parked managed holder at ANY priority — the arbiter
	// already decided the park ends. It stands while a foreign claim still
	// waits; once none does, the mark clears and the park goes on.
	if candidate.role != "" && candidate.yielded && now.Before(candidate.yieldUntil) {
		if demand, ok := a.anyForeignDemand(req.Card, req.Owner, now); ok {
			return yield(yieldReasonIdleFlip, demand)
		}
		candidate.yielded = false
		candidate.yieldUntil = time.Time{}
		if err := a.store.insert(candidate, req.Card); err != nil {
			return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
		}
	}
	// The coder's grace is the coder's (coderturn.go): a managed holder on a
	// sessionless job finishes it and yields to an equal external waiter. The
	// actor releases at the job boundary instead of parking (INV-execution-20).
	// THE EXTERNAL BOUNDARY GRACE anchors here (operator 2026-12-13,
	// llmbatch.go): the renewal that names no job or a NEW job IS the holder's
	// job boundary — the moment the persona_a hand's clock runs from. A renewal
	// naming the SAME in-flight job is a mid-job heartbeat: the job is running,
	// the holder is no longer at its boundary, so a standing anchor is STALE
	// and is cleared (the persona_a hand cannot fire mid-job). The first park
	// renewal anchors; renewals that keep naming no job continue the same park
	// and leave the anchor standing (the clock keeps running).
	if candidate.role != "" {
		if req.JobID == "" {
			// A park renewal names no job: the FIRST one is the boundary
			// moment; the rest continue the park.
			if _, anchored := a.boundarySince[req.Owner]; !anchored {
				a.noteBoundary(req.Owner, now)
			}
		} else if req.JobID != row.jobID {
			// A NEW job: the previous one ended — a boundary moment, the
			// clock runs from here.
			a.noteBoundary(req.Owner, now)
		} else {
			// The SAME in-flight job: a heartbeat, not a boundary. Clear any
			// standing anchor — the persona_a hand must not fire mid-job.
			a.forgetBoundary(req.Owner)
		}
		job := req.JobID
		if job == "" {
			job = row.jobID
		}
		if !a.managedGrace(job) {
			if demand, ok := a.managedBoundaryDemand(req.Card, candidate, job, now); ok {
				return yield("same_priority_waiter", demand)
			}
		}
	}
	// THE BOUNDARY YIELD (operator 2026-11-01: "persona_a doesnt get grace
	// against same prio… it finishes job and yields to same prio; But coder
	// keeps grace"): an EXTERNAL (unit-less) holder's renewal naming a NEW
	// job IS its job boundary. Amended 2026-11-11 ("always group the loaded
	// model of same prio ... The only exception would be coder"): at that
	// boundary the card goes to an equal CODER TURN, or to an equal claim past
	// the band wait window; any other equal work waits for the batch
	// (group.go boundaryDemand). The renewal that names the SAME job is a
	// mid-job heartbeat and never yields (INV-arbiter-2's equal-prio
	// no-preempt holds for the current job). A MANAGED holder keeps its grace
	// against same-priority demand (only strictly-stronger yields — the
	// INV-queue-3 rule above).
	// THE TURN BOUND (operator law: "it finishes job and yields to same
	// prio" — a TURN is one queue job, never a multi-step workflow): a
	// same-job renewal is a heartbeat ONLY within the turn bound. A workflow
	// that rides one job id past it (persona_a's generate->QC->video lease) is
	// past its turn and at its boundary under waiting demand.
	// The turn's age is the ROW's created_at — the first take of the row's
	// CURRENT job (store.insert re-stamps it only when the job changes,
	// CO-66b): never `start` (that column is the LAST RENEWAL and a workflow
	// renews forever without aging) and never reset by a release +
	// re-acquire under the same job id — the turn clock is unevadable.
	newJob := candidate.role == "" && req.JobID != "" && req.JobID != row.jobID
	pastTurn := candidate.role == "" && req.JobID != "" && req.JobID == row.jobID && !row.createdAt.IsZero() &&
		now.Sub(row.createdAt) > time.Duration(extTurnBoundSecs)*time.Second
	if pastTurn {
		if demand, ok := a.boundaryDemand(req.Card, req.Owner, candidate.priority, now); ok {
			candidate.yielded = true
			candidate.yieldUntil = now.Add(time.Duration(ttl) * time.Second)
			if err := a.store.insert(candidate, req.Card); err != nil {
				// The yield is a row write or it is nothing: answered
				// "renewed" on a failed write, the boundary was dropped and
				// nobody knew.
				return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
			}
			return yield("turn_bound_exceeded", demand)
		}
	}
	if newJob {
		if demand, ok := a.boundaryDemand(req.Card, req.Owner, candidate.priority, now); ok {
			// Mark the holder yielded so the acquire routes work past it
			// (grant.go's `released || yielded` routing): the yield is
			// ENFORCED at the boundary, not merely advised.
			candidate.yielded = true
			candidate.yieldUntil = now.Add(time.Duration(ttl) * time.Second)
			if err := a.store.insert(candidate, req.Card); err != nil {
				return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
			}
			return yield("same_priority_waiter", demand)
		}
	}
	// THE HOST'S TURN (CO-66, hostturn.go): at either boundary above, an
	// excluded claim on ANY card is weighed like a claim on this card, since
	// the host lock shuts it out wherever an external lease lives. The row is
	// not marked yielded: the claim is not for this card, and the mark would
	// route this card's own waiters past a holder still finishing its job.
	// The holder's next job is kept off by the acquire's host-turn bar.
	if newJob || pastTurn {
		if demand, ok := a.hostBoundaryDemand(candidate, now); ok {
			return yield("host_ram_priority", demand)
		}
	}
	// The renewal goes on to the job it names (CO-66b): the row records it, so
	// that job's heartbeats are heartbeats and its turn starts here
	// (store.insert re-stamps the turn clock when the job changes). Only an
	// unyielded answer records it: a holder told to yield stops at this
	// boundary, and its later acquire for that job is no own-job resume.
	if req.JobID != "" && req.JobID != row.jobID {
		candidate.jobID = req.JobID
		// THE BATCH-LEAVER MARK (docs/BATCH_RELEASE_PLAN.md item 3, R2): a new
		// job starting on the row ends the leaver state — the holder is no
		// longer between jobs, so the card's handoff is decided at the NEXT
		// job's end, not now. The mark stands only while the holder parks.
		a.clearBatchLeaver(req.Card)
		if err := a.store.insert(candidate, req.Card); err != nil {
			return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store write failed: %v", err))}
		}
	}
	// THE BATCH-LEAVER MARK AT A PARK (docs/BATCH_RELEASE_PLAN.md item 3, R2):
	// a managed renewal that names no job is a park. A parked holder whose
	// last job was batch and whose model has no queued work is a batch leaver
	// for as long as it parks: a strong claim takes the card at once
	// (decision.go), not after the idle-flip window, which assumes the
	// model's next request is coming. The mark follows the park at every
	// renewal: work queued for the model, or a new job (above), clears it.
	// Until 2026-12-02 the mark was set at a release only, so the park-side
	// rule never ran: an equal claim waited the whole idle-flip window
	// behind a finished batch job (30 s on the card-1, the park's own 300 s on
	// the card-2, whose window is 3600 s).
	if req.JobID == "" && candidate.role != "" {
		if a.batchLeaverFree(req.Card, candidate, now) {
			a.noteBatchLeaver(req.Card, candidate.id)
		} else if a.batchLeaver[req.Card] == candidate.id {
			a.clearBatchLeaver(req.Card)
		}
	}
	a.forgetYield(req.Owner)
	return Result{State: "renewed", LeaseID: req.Owner, TTLSeconds: ttl}
}

// demandAgeAt returns the whole-second wait age of a demand's wait-start anchor,
// clamped at zero (INV-arbiter-3).
func demandAgeAt(waitStart, now time.Time) int {
	if waitStart.IsZero() {
		return 0
	}
	age := int(now.Sub(waitStart).Seconds())
	if age < 0 {
		age = 0
	}
	return age
}

// strongerDemand returns the most-urgent non-withdrawn waiting claim on card
// that is strictly more urgent than owner (INV-arbiter-3), or ok=false when none
// waits. It is the card-local (INV-arbiter-10) demand signal renew reports.
func (a *Arbiter) strongerDemand(card, owner string, priority int, now time.Time) (waitClaim, bool) {
	return a.strongerDemandExcept(card, owner, priority, now, nil)
}

// strongerDemandExcept is strongerDemand without the claims skip reports
// (nil skips none).
func (a *Arbiter) strongerDemandExcept(card, owner string, priority int, now time.Time, skip func(waitClaim) bool) (waitClaim, bool) {
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil || len(claims) == 0 {
		return waitClaim{}, false
	}
	var best waitClaim
	found := false
	for _, c := range claims {
		if c.OwnerID == owner || c.Withdrawn || (skip != nil && skip(c)) {
			continue
		}
		if higherPriority(c.Priority, priority) && (!found || c.Priority < best.Priority) {
			best, found = c, true
		}
	}
	return best, found
}

// anyForeignDemand returns the oldest non-withdrawn waiting claim on card from
// another requester, whatever its priority (the idle-flip yield's demand
// signal: the arbiter already judged the waiter strong enough when it marked
// the row).
func (a *Arbiter) anyForeignDemand(card, owner string, now time.Time) (waitClaim, bool) {
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil || len(claims) == 0 {
		return waitClaim{}, false
	}
	var best waitClaim
	found := false
	for _, c := range claims {
		if sameRequester(c.OwnerID, owner) || c.Withdrawn {
			continue
		}
		if !found || c.WaitStart.Before(best.WaitStart) {
			best, found = c, true
		}
	}
	return best, found
}

// extTurnBoundSecs is the "current turn" bound for an EXTERNAL (unit-less)
// holder: one turn is one queue job; a workflow lease riding one job id past
// this bound is past its turn and at its boundary (boundaryDemand's rule) at
// the renewal. Managed holders are exempt (their grace is the law's point).
const extTurnBoundSecs = 300

// ensure wire is referenced for the refusal vocabulary.
var _ = wire.Refusal{}
