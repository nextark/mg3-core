package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// flipHoldUnlocked reports whether the flip-hold on a released holder's card has
// unlocked at now (INV-arbiter-5): there is no hold, the hold window has
// elapsed, or resident-demand pressure is present (a non-withdrawn waiting
// claim on the card, INV-arbiter-11). A provably-dead holder is reaped by the
// caller (INV-arbiter-8), which also unlocks. Idle residency (no demand, hold
// still open) keeps the hold — the release-side restore stays deferred.
func (a *Arbiter) flipHoldUnlocked(h *holder, now time.Time, bounds config.ArbiterBounds) bool {
	if h == nil || h.flipHoldUntil.IsZero() {
		return true
	}
	if !now.Before(h.flipHoldUntil) {
		return true // INV-arbiter-5: the hold window has elapsed.
	}
	return a.demandPressure(h.card, now)
}

// demandPressure reports whether the card currently has resident-demand pressure
// (INV-arbiter-5): a non-withdrawn waiting claim, which is either a fresh P1
// demand or same-card resident work still waiting (INV-arbiter-11). Absent the
// claim the card is idle and the hold stays.
// managedDemandPressure is demand pressure from MANAGED lane claims only
// (unit != ""). Per the operator's 2026-10-31 grace ruling: external
// (unit-less) waiters never suppress the managed holder's turn-end grace —
// "But coder keeps grace" — while queued managed work still does ("no GPU
// idle while work is queued", the 2026-10-30 rule).
func (a *Arbiter) managedDemandPressure(card string, now time.Time) bool {
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil {
		return false
	}
	for _, c := range claims {
		if c.Withdrawn || c.Unit == "" {
			continue
		}
		return true
	}
	return false
}

func (a *Arbiter) demandPressure(card string, now time.Time) bool {
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil {
		return false
	}
	return demandPressureOf(claims)
}

// demandPressureOf is the demand-pressure predicate over one card's waiting
// claims (the one definition, shared by the store-backed demandPressure and
// the claimable view, whose claims the view loop already read — ): a
// non-withdrawn claim is either a fresh P1 demand or same-card resident work
// still waiting (INV-arbiter-5/11); the caller's read owns the freshness
// filter (the fence read's window, INV-arbiter-11), so the predicate itself
// weighs only the rows handed to it.
func demandPressureOf(claims []waitClaim) bool {
	for _, c := range claims {
		if c.Withdrawn {
			continue
		}
		if c.Priority <= 1 || !c.WaitStart.IsZero() {
			return true
		}
	}
	return false
}

// pendingRestore records the OWED resident restore per card: a flip-debt
// holder leaving the card (unlock/reap) leaves the resident stopped and owed
// a restore (the original: "whatever it stopped is owed a restore — recorded as a deferred restore"). The record ships with the next grantless
// result while the card is free (takePendingRestore); a fresh grant on the
// card supersedes it — the new flip family owes the restore at its own
// release (INV-arbiter-5).

// notePendingRestore records the owed restore for a flip-debt holder leaving.
func (a *Arbiter) notePendingRestore(card, leaseID string, flipAnchor time.Time) {
	if flipAnchor.IsZero() {
		return // no flip debt: this holder stopped nothing
	}
	if a.pendingRestore == nil {
		a.pendingRestore = map[string]string{}
	}
	if _, exists := a.pendingRestore[card]; !exists {
		a.pendingRestore[card] = leaseID
	}
	if a.restoreFreedAt == nil {
		a.restoreFreedAt = map[string]time.Time{}
	}
	a.restoreFreedAt[card] = a.now() // the latest leaver anchors the grace
}

// takePendingRestore mints the owed restore for the first card that is free
// of live holders (the original's no-flap condition: the reaper restarts the
// resident only once the card is clear). One restore rides one result. It is
// one hold of its own (A6): it may SHIP a restore (the resident's start
// ticket moves the host), so the host probes it runs — and every probe a
// caller runs after it (Acquire's later host decision, the sweep's next
// poll) take a fresh picture, exactly as the old per-call probes did.
func (a *Arbiter) takePendingRestore() *wire.RuntimeGrant {
	a.beginHold()
	for card, leaseID := range a.pendingRestore {
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			continue
		}
		now := a.now()
		checker := a.checkerFor(card)
		busy := false
		for _, r := range rows {
			if holderFromRow(r, card, a.liveness, a.hostram, now).holdsNow(checker, now) {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		// THE CARD LOCK'S RESTORE SUPPRESSION (the card-lock design note point 5
		// / R4c): while a lock stands whose pinned unit is NOT the card's
		// resident, a resident restore would flip the locked model out — so no
		// restore ships and the debt STAYS pending (it fires at the next sweep
		// after the unlock). The lock creates no new restore debt; it only gates
		// this pre-existing one. Under a.mu (cardLockRestoreBlocked → cardLocked).
		if a.cardLockRestoreBlocked(card) {
			continue
		}
		// A waiter is about to take the card: restoring the resident now only
		// loads 22 GiB that the waiter's flip stops again (PLAN.md F9,
		// 2026-11-04 11:34: a restore shipped on the very refusal that answered
		// a waiting P2 render, then the cool-off barred the flip; the card-1 sat
		// dark for eight minutes). The restore stays owed until the card is
		// free AND unclaimed ("no GPU idle while work is queued").
		if a.demandPressure(card, now) {
			continue
		}
		// A speculative restore has no waiting request. Preserve the released
		// model until its announced batch gap ends, even after a waiter leaves.
		gapOpen := false
		for _, gap := range a.batchMore[card] {
			if now.Before(gap.end) {
				gapOpen = true
				break
			}
		}
		if gapOpen {
			continue
		}
		// The restore grace (operator 2026-11-06, "the interrupted model loads
		// is a bug"): a borrower between its own jobs leaves the card free for
		// seconds, and a restore shipped in that gap is stopped again by its
		// next claim before it is ready — 85 of 92 card-1 loads from 2026-11-04
		// to 11-06 were. The restore waits the card's grace from the last
		// leaver. Real demand never waits on it: a waiting claim takes the
		// card itself and loads what it needs (the demandPressure gate above).
		// THE BATCH-LEAVER RULE (R2): a card
		// whose most recent holder left as a batch leaver (its job done, its
		// model's queue empty) does not wait out the restore grace for its
		// handoff — the grace assumes the model's next request is coming, and a
		// batch's end is known. The card goes to the best waiter at once; the
		// resident's owed restore still rides the switch (takePendingRestore
		// clears the pending record below when the card is free).
		if a.batchLeaver[card] == "" && now.Sub(a.restoreFreedAt[card]) < a.cardRestoreGrace(card) {
			continue
		}
		// A card an excluded runtime holds besides its own restores only once
		// that runtime is gone (its lease ended, its unit positively stopped)
		// and no claim of it is about to empty the card again (heldcards.go).
		if a.heldCardHolder(card, now) != "" || a.heldCardWanted(card, now) {
			continue
		}
		// INV-arbiter-6 holds for the restore like for any load: the borrower's
		// process can keep its VRAM after its lease ends (a render cache held
		// 19 GiB of the card-1 at 2026-11-06 16:50), and a resident started under
		// it never reaches ready — it stalled up to 299 s until the next claim
		// stopped it. Unproven or below-floor stays owed. A resident already
		// up is its own proof; the plane answers that restore as already resident.
		if !a.residentActive(card) {
			floor := a.floorFor(card)
			if free, err := a.probeVRAM(card, floor, now); err != nil || free < floor {
				continue
			}
		}
		delete(a.pendingRestore, card)
		a.leaseEvent(card, &holder{id: leaseID}, "restore_start", "card_free", "", "INV-arbiter-5")
		return a.restoreStart(card, leaseID, now)
	}
	return nil
}

// leaseEvent is the one-line trace of every lease transition the arbiter takes
// against a holder (PLAN.md F5, 2026-11-04): a removal, a release, a yield or
// a restore, naming the card, the holder, the requester that triggered it and
// the invariant that allowed it. Until this line existed, the deletions that
// killed four renders in one day left no trace at all.
func (a *Arbiter) leaseEvent(card string, h *holder, event, reason, requester, inv string) {
	id, role, prio := "", "", 0
	if h != nil {
		id, role, prio = h.id, h.role, h.priority
	}
	a.tracef("lease_event card=%s owner=%s role=%q priority=%d event=%s reason=%s requester=%s inv=%s",
		card, id, role, prio, event, reason, requester, inv)
}

// residentDemandBlocksFlip is the INV-arbiter-5 grant-side protection (the
// refusal table's `deferred (flip_hysteresis)` — "recent flip with pending
// same-card resident demand"): inside the flip-hold window a BORROWER's flip
// is barred exactly while same-card resident work waits that the requester
// does not strictly outrank (the original). A request for
// the resident's own lane IS that resident work: its flip is the flip back
// the hold protects, never barred by it. Idle weights alone do not block a
// live borrower; an unreadable claim set is no demand evidence.
//
// Against an EXTERNAL borrower an equal-priority resident claim bars the flip
// only when it would win the tie itself: a coder turn's, or one past the
// band wait window (group.go boundaryDemand, decision.go tieRefused). Every
// other equal resident job is refused behind the external claim (a job with
// no session yields to an equal external waiter, coderturn.go), so counting
// it here left the card to nobody: 2026-11-18 01:07:21-01:15:52 the card-2
// stood empty for 8.5 minutes, Persona-A's P2 claim answered "flip hold" for the
// P2 persona-i-vision claims that were answered higher_priority_waiter for it.
func (a *Arbiter) residentDemandBlocksFlip(card string, req Request) bool {
	// The the original's resident_demand is demand for the
	// RESIDENT's own model — NOT idle borrower weights ("idle weights alone do
	// not block a live borrower"). The claim's unit classifies it (schema v6);
	// a pre-existing unclassified claim (empty unit) is an idle weight, the
	// fail-safe direction.
	resident := ""
	if c, ok := a.reg.Card(card); ok {
		resident = c.ResidentModelKey()
	}
	// The requester is the resident demand itself (2026-11-17 13:43-13:51: a
	// P1 for card-a-q5 after a swap to card-a-q6 was barred on an idle card by the
	// queue's claim for the same job, read as other resident work).
	if resident == "" || a.laneUnit(card, req.Unit) == resident {
		return false
	}
	now := a.now()
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil {
		return false
	}
	for _, c := range claims {
		if c.Withdrawn || c.OwnerID == req.Owner {
			continue // the requester's own claim is not other resident work
		}
		if a.laneUnit(card, c.Unit) != resident {
			continue // borrower/other-model demand is an idle weight here
		}
		if c.Priority < req.Priority {
			return true // stronger resident work waits: bar the flip
		}
		if c.Priority == req.Priority && (req.Unit != "" || a.coderClaim(c) || a.claimStarved(c, now)) {
			return true // an equal claim that keeps or wins the card: bar the flip
		}
	}
	return false
}

// flipHeld reports whether card has a flip-hold that is still open at now
// (INV-arbiter-5). It returns false when the hold has unlocked (dead holder
// reaped, demand pressure, or elapsed) or there is no hold.
func (a *Arbiter) flipHeld(h *holder, now time.Time, bounds config.ArbiterBounds) bool {
	if h == nil || h.flipHoldUntil.IsZero() {
		return false
	}
	return !a.flipHoldUnlocked(h, now, bounds)
}

// applyFlipHoldUnlock enforces INV-arbiter-5 once the hold has unlocked: the
// released holder is removed so the decision proceeds with no winner, and the
// flip anchor is cleared so a fresh anchor may be set on the next grant
// (INV-arbiter-5 anchor inheritance). When the requester is the released holder
// itself (re-acquiring), only the anchor is cleared. onWinner is returned for
// the caller to use in the decision switch.
func (a *Arbiter) applyFlipHoldUnlock(ls *leaseState, req Request, bounds config.ArbiterBounds, onWinner *holder) *holder {
	if onWinner == nil || onWinner.flipHoldUntil.IsZero() {
		return onWinner
	}
	// The unlock is the RELEASE-side restore (INV-arbiter-5: "the release-side
	// restore is deferred"). A live, unreleased holder is a lease, not a
	// restore anchor: its row is never reaped here, whatever the hold window or
	// the waiting demand says — only its owner, its TTL or proven death
	// (INV-arbiter-8) end it. Live incident 2026-11-04 (PLAN.md O1/O2): every
	// external grant over a resident carried a hold, and the first managed
	// request after it deleted the live lease and restarted the resident on
	// top of the running work — four renders killed, one scoring run OOMed.
	// The hold stays on the row so the holder's later release still defers
	// the restore.
	if !onWinner.released {
		return onWinner
	}
	if a.flipHoldUnlocked(onWinner, ls.now, bounds) {
		a.notePendingRestore(req.Card, onWinner.id, onWinner.flipAnchorTS)
		a.clearFlipAnchor(req.Card)
		if onWinner.id != req.Owner {
			a.leaseEvent(req.Card, onWinner, "reap", "flip_hold_unlocked", req.Owner, "INV-arbiter-5")
			ls.reap(onWinner.id)
			_ = a.store.delete(onWinner.id)
			return nil
		}
		onWinner.flipHoldUntil = time.Time{}
		return onWinner
	}
	return onWinner
}
