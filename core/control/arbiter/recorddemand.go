package arbiter

// Demand-only lease-API entry point (INV-arbiter-11/12, INV-execution-6).
//
// Recording demand must NEVER grant. The Acquire path runs the full admission
// decision, so a demand delivery on a free card would be GRANTED (taking the
// card the job is only waiting for) — the pre-fix wiring relied on the
// INV-arbiter-6 VRAM fence to make that unreachable. This entry point removes
// the possibility instead of relying on a fence: it lands the durable waiting
// claim and never runs the admission decision at all, so there is no grant
// path by construction — whatever the card's state. The control wiring's
// undo-and-fail-batch guard stays as defense-in-depth but is unreachable for
// demand rows.

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// DemandRecorded is RecordDemand's success outcome: the durable waiting claim
// landed (INV-arbiter-11). It is not a lease outcome — it never carries a
// lease id, and a demand delivery can never answer "granted".
const DemandRecorded = "recorded"

// RecordDemand lands ONE durable waiting claim for a waiting job's typed
// demand row (the exclusion class's "resident unit + job id + live owner
// proof", INV-arbiter-12 / INV-execution-6) and returns its outcome. It is
// the demand-only lease API: no admission decision, no lease, no grant.
//
// The claim lands only WITH the live-owner proof (INV-arbiter-12: "unknown or
// unproven demand is not authority"). The proof is re-verified here against
// the demand holder's REAL lease activity — the same lease row Claimable's
// demand accounting re-derives it from (hostRAMQueued, claimable.go), so the
// producer's and the consumer's proofs can never disagree about the holder:
//
//   - the request's owner carries a lease row (unknown demand is not
//     authority);
//   - the row is a LIVE lease — in force under its bounded TTL and not
//     released (INV-arbiter-9/12), whose recorded owner identity (PID +
//     start-ticks, INV-arbiter-1) verifies against the kernel THIS cycle
//     (a heartbeat alone, and a reused PID, are never liveness evidence);
//   - the request's claimed owner PID IS that recorded identity (the typed
//     row's proof names the same owner the lease records).
//
// Outcomes (the arbiter's decision buckets; the wire vocabulary is mapped at
// the lease API's wire boundary, see refusalstate.go):
//
//   - DemandRecorded: the durable claim landed (keyed (client, job) exactly
//     like the refusal residue — INV-arbiter-11; a repeat delivery by the
//     same (client, job) refreshes the claim's wait-start anchor, and a
//     withdrawn claim is never resurrected).
//   - owner_unproven: the live-owner proof does not verify — nothing is
//     recorded (unproven demand is not authority).
//   - not_ready: the request names the owner's own in-flight job on this
//     card — the lease it already holds, not waiting demand (the same skip
//     the refusal path applies — INV-arbiter-11).
//   - no_card / other: the named fences every entry point carries
//     (INV-arbiter-7/10 for an unknown card; a failed durable write fails
//     closed — failures.md Root 4/11).
//
// It never returns "granted".
func (a *Arbiter) RecordDemand(req Request) Result {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	// INV-queue-4: the demand adapter carries the admitted priority unchanged
	// into the durable claim. The same lease-boundary rule applies here: an
	// out-of-range priority is rejected, never clamped, defaulted or re-ranked
	// (a claim's priority is demand authority — it must be one the admission
	// actually admitted).
	if err := wire.ValidateLeasePriority(req.Priority); err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, err.Error())}
	}
	if _, ok := a.reg.CardArbiterBounds(req.Card); !ok {
		// INV-arbiter-7/10: an unknown card fences — it never guesses.
		return Result{State: refusalKindNoCard, RetryAfter: retryUnknownCardSecs * time.Second}
	}

	now := a.now()
	row, existed, err := a.store.ownerState(req.Owner)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store read failed: %v", err))}
	}
	if !existed {
		// Unknown demand is not authority (INV-arbiter-12): a claim with no
		// lease activity behind it records nothing.
		return Result{State: refusalKindOwnerUnproven,
			Refusal: refuse(req, "no lease activity behind this demand (unknown demand is not authority)")}
	}

	// The live-owner proof (INV-arbiter-1/9/12): the owner's own lease row is
	// live this cycle and the request names that exact identity.
	h := holderFromRow(row, req.Card, a.liveness, a.hostram, now)
	if !h.leaseLive(a.checkerFor(req.Card), now) || req.OwnerPID != row.ownerPID {
		// Unproven demand is not authority: the recorded claim would not be
		// counted demand (Claimable re-derives the same proof), so landing it
		// would fabricate demand pressure. Nothing is recorded.
		return Result{State: refusalKindOwnerUnproven,
			Refusal: refuse(req, "demand owner proof unproven (unproven demand is not authority)")}
	}

	// INV-arbiter-11: the owner's own in-flight job on this card is the lease
	// it already holds, not waiting demand — the same (client, job) skip the
	// refusal path applies. A DIFFERENT job waiting behind its own owner's
	// lease is real demand and is recorded below.
	if row.cardID == req.Card && (req.JobID == "" || req.JobID == row.jobID) {
		return Result{State: refusalKindNotReady,
			Refusal: refuse(req, "the owner's own in-flight job is not waiting demand")}
	}

	// The durable waiting claim (INV-arbiter-11): keyed (client, job), with
	// the demand's wait age from now. The upsert is the same guarded one the
	// refusal path uses — a withdrawn claim is never resurrected.
	if err := a.store.insertClaim(req.Card, waitClaim{
		ClaimID:   claimID(req.Owner, req.JobID),
		OwnerID:   req.Owner,
		ClientID:  req.Owner,
		JobID:     req.JobID,
		Unit:      req.Unit,
		Priority:  req.Priority,
		CreatedAt: now,
		WaitStart: now,
	}); err != nil {
		// Fail closed (failures.md Root 4/11): the claim is NOT durable, so
		// never answer as if the demand were recorded.
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
	}
	return Result{State: DemandRecorded}
}

// DemandWithdrawn is WithdrawDemand's success outcome: the (client, job)
// waiting claim is withdrawn, terminally (INV-arbiter-11).
const DemandWithdrawn = "withdrawn"

// WithdrawDemand is RecordDemand's other half: it withdraws ONE typed demand
// row's waiting claim when its job stops waiting, and nothing else. No lease
// row is read or ended and no decision record is minted.
//
// A typed row's owner is the live excluded lease holder (DemandHolder), and the
// slot actor's lease id is stable, so that holder's NEXT lease can name the
// very job its row was recorded for. A withdrawal through Release then matched
// the live lease and ended it, and the plane stopped the start the lease had
// just admitted (2026-11-10 05:03:52, `arbiter_stop grant=<own lease>`). A
// job's demand ending is never its owner's lease ending: the actor owns its
// lease (the lease-lifetime law, docs/contracts/arbiter.md).
//
// Outcomes: DemandWithdrawn; not_ready when no live claim stands (a grant
// consumed it, or it was never recorded: nothing waits); no_card and other
// are the named fences (a failed write fails closed).
func (a *Arbiter) WithdrawDemand(req Request) Result {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	if _, ok := a.reg.CardArbiterBounds(req.Card); !ok {
		return Result{State: refusalKindNoCard, RetryAfter: retryUnknownCardSecs * time.Second}
	}
	withdrew, err := a.withdrawClaim(req.Card, req.Owner, req.JobID)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not withdrawn: %v", err))}
	}
	if !withdrew {
		return Result{State: refusalKindNotReady, Refusal: refuse(req, "no waiting claim stands for this job")}
	}
	return Result{State: DemandWithdrawn}
}

// withdrawClaim withdraws the live (client, job) claim on card, terminally
// (INV-arbiter-11: a withdrawn claim never resurrects), and reports whether one
// stood. Release's cancel and WithdrawDemand share it.
func (a *Arbiter) withdrawClaim(card, owner, jobID string) (bool, error) {
	claim := claimID(owner, jobID)
	live, err := a.store.claimExists(card, claim)
	if err != nil || !live {
		return false, err
	}
	if err := a.store.setClaimWithdrawn(card, claim); err != nil {
		return true, err
	}
	a.noteHoldEnded(card)
	return true, nil
}
