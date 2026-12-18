package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Held cards: a host-RAM-excluded runtime that holds other cards besides its
// own entry (operator 2026-11-14, excluded_runtime-deepseek on the card-2 and the card-1:
// "let's do all three ... especially with the card-1 having 32 GB of vram").
//
// The holding is a config fact (models.json `holds_cards`, config validates it)
// and it extends the host lock (INV-arbiter-12) instead of running beside it:
//   - the runtime's admission waits until every held card is empty: no live
//     lease, nothing loaded (the card's resident stop ships with the refusal,
//     as the flip's does), VRAM floor met;
//   - while its lease is live or its unit is not positively stopped, nothing
//     runs on a held card: there is no spare there (hostLockSpares);
//   - while its claim stands, a request on a held card waits for it at the
//     priority rules a claim on the card itself would get (a stronger claim, or
//     an equal one past its band's wait window), and a managed holder there
//     yields to it (hostLockYield; its running job finishes first);
//   - a held card's owed restore waits for the card to be released, then runs
//     the ordinary owed-restore path (takePendingRestore).
// A runtime that declares no held cards behaves exactly as before.

// heldCards are the cards an excluded runtime holds besides its own entry.
func (a *Arbiter) heldCards(unit string) []string {
	if unit == "" || !a.isExcluded(unit) {
		return nil
	}
	m, ok := a.reg.Model(unit)
	if !ok {
		return nil
	}
	return m.HoldsCards()
}

// holdsCard reports whether an excluded runtime holds card besides its own.
func (a *Arbiter) holdsCard(unit, card string) bool {
	if unit == "" || !a.isExcluded(unit) {
		return false
	}
	m, ok := a.reg.Model(unit)
	return ok && m.Holds(card)
}

// cardHoldable reports whether any configured runtime holds card: only such a
// card pays for the residency probe below.
func (a *Arbiter) cardHoldable(card string) bool {
	for _, key := range a.reg.ModelKeys() {
		if a.holdsCard(key, card) {
			return true
		}
	}
	return false
}

// heldCardHolder names what holds card for an excluded runtime that holds it,
// "" when nothing does: a live lease of such a runtime on any card, or such a
// runtime's unit not positively stopped. Unreadable facts hold it.
func (a *Arbiter) heldCardHolder(card string, now time.Time) string {
	if !a.cardHoldable(card) {
		return ""
	}
	for _, own := range a.cards {
		rows, err := a.store.holdersOnCard(own)
		if err != nil {
			return "held_card_unreadable=" + own
		}
		for _, row := range rows {
			if !a.holdsCard(row.role, card) {
				continue
			}
			if h := holderFromRow(row, own, a.liveness, a.hostram, now); h.leaseLive(a.checkerFor(own), now) {
				return "held_by=" + h.id
			}
		}
	}
	runtime, err := a.loadedExcludedRuntime()
	if err != nil {
		// A live lease of a runtime that does not hold the card proves the
		// unit up is that one (excluded units conflict); else unknown holds.
		if a.hostLockHolder(now) != "" {
			return ""
		}
		return "excluded_residency_unreadable"
	}
	if a.holdsCard(runtime, card) {
		return "excluded_loaded=" + runtime
	}
	return ""
}

// heldCardWanted reports a standing claim of an excluded runtime that holds
// card: the card is about to be emptied for it, so its resident is not restored
// in the meantime (the restore's "a waiter is about to take the card", F9).
func (a *Arbiter) heldCardWanted(card string, now time.Time) bool {
	if !a.cardHoldable(card) {
		return false
	}
	for _, own := range a.cards {
		claims, err := a.store.waitClaims(own, now, a.claimFresh(own))
		if err != nil {
			continue
		}
		for _, c := range claims {
			if !c.Withdrawn && a.holdsCard(c.Unit, card) {
				return true
			}
		}
	}
	return false
}

// heldCardsEmpty is an excluded admission's proof that every card it holds is
// empty, in this order: no live lease on it, nothing loaded, its VRAM floor met.
// why names the first card that is not; a loaded card's resident stop rides the
// refusal (the flip's stop record: the plane stops the card's loaded runtime) and
// the card owes its restore from here. "" admits.
func (a *Arbiter) heldCardsEmpty(req Request, now time.Time) (why string, stop *wire.RuntimeGrant) {
	for _, card := range a.heldCards(req.Unit) {
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			return "held_card_unreadable=" + card, nil
		}
		for _, row := range rows {
			if h := holderFromRow(row, card, a.liveness, a.hostram, now); h.leaseLive(a.checkerFor(card), now) {
				return "held_card_leased=" + card + ":" + h.id, nil
			}
		}
		if loaded := a.loadedRuntimeKey(card); loaded != "" || a.residentActive(card) {
			stopTarget := a.loadedRuntimeKey(card)
			if stopTarget == "" {
				stopTarget = "resident"
			}
			a.disarmResident(card)
			a.notePendingRestore(card, req.Owner, now)
			if a.heldEmptying == nil {
				a.heldEmptying = map[string]string{}
			}
			a.heldEmptying[card] = claimID(req.Owner, req.JobID)
			// A record the registry cannot mint rides one named journal
			// line (Reviewer blocker 4); the held-card outcome is unchanged.
			stopGrant, why := a.runtimeGrant(card, stopTarget, wire.RuntimeDecisionStop, req.Owner, req.JobID,
				now.Add(time.Duration(restoreActuationWindowSecs)*time.Second), nil)
			if stopGrant == nil {
				a.leaseEvent(card, &holder{id: req.Owner}, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
			} else {
				// ROW L52: the arbiter's OWN stop of the held card's loaded unit
				// is on record (stoprecord.go). The key is the unit the stop NAMES
				// — the card's loaded runtime, the same identity the wire grant
				// carries: that is the loaded-runtime row's own recorded unit, so
				// the terminal seam reads it (r.role) and the release body
				// releases THAT row at its terminal. The excluded requester's own
				// row is NOT keyed here: its unit was never stopped (D5 — a
				// failed run whose unit the arbiter did not stop keeps its
				// warm-park lease).
				a.noteStoppedUnit(card, stopGrant.Runtime, stopGrant.GrantID, stopGrant.JobID, now)
			}
			return "held_card_loaded=" + card + ":" + stopTarget, stopGrant
		}
		floor := a.floorFor(card)
		if free, err := a.probeVRAM(card, floor, now); err != nil || free < floor {
			return "held_card_vram=" + card, nil
		}
	}
	return "", nil
}

// heldClaimOwed returns the excluded claim, of another requester, that holds
// the request's card and that the request owes the card to: a stronger one, an
// equal one past its band's wait window (excludedClaimOwed's rule, card-scoped),
// or an equal one when the request would load the card rather than ride what it
// has loaded, or the claim's stop of the card has shipped: a batch keeps its
// loaded card, a card being emptied for the claim is the claim's (the flip in
// flight's rule, and llmbatch.go's "a card the holder has released is owed to
// the claim").
// A resume of the requester's own job on its own row is never barred
// (hostTurnBars' rule).
func (a *Arbiter) heldClaimOwed(req Request, now time.Time) (waitClaim, bool) {
	if !a.cardHoldable(req.Card) {
		return waitClaim{}, false
	}
	row, own, err := a.store.ownerState(req.Owner)
	if err == nil && own && (req.JobID == "" || req.JobID == row.jobID) {
		return waitClaim{}, false
	}
	var best waitClaim
	found := false
	for _, card := range a.cards {
		c, ok := a.claimAgainst(card, req.Owner, now, func(c waitClaim) bool {
			if !a.holdsCard(c.Unit, req.Card) {
				return false
			}
			loads := req.Unit == "" || a.loadedRuntimeKey(req.Card) != req.Unit ||
				a.heldEmptying[req.Card] == claimID(c.OwnerID, c.JobID)
			return a.excludedClaimOwed(c, req.Priority, now) || (c.Priority == req.Priority && loads)
		})
		if ok && (!found || c.Priority < best.Priority) {
			best, found = c, true
		}
	}
	return best, found
}

// heldCardYield finds the claim a MANAGED holder on a held card yields to: an
// excluded claim holding its card that is stronger, or equal while the holder
// is parked idle or once the claim is past its band's wait window. The slot ends
// a park at once and a running job at its boundary, so equal work never cuts a
// running generation.
func (a *Arbiter) heldCardYield(owner string, h *holder, now time.Time) (waitClaim, bool) {
	if !a.cardHoldable(h.card) {
		return waitClaim{}, false
	}
	idle := a.managedHolderIdle(h, now)
	var best waitClaim
	found := false
	for _, card := range a.cards {
		c, ok := a.claimAgainst(card, owner, now, func(c waitClaim) bool {
			if !a.holdsCard(c.Unit, h.card) {
				return false
			}
			return higherPriority(c.Priority, h.priority) ||
				(c.Priority == h.priority && (idle || a.claimStarved(c, now)))
		})
		if ok && (!found || c.Priority < best.Priority) {
			best, found = c, true
		}
	}
	return best, found
}

// noteHeldRestores records, at an excluded grant, the owed restore of every
// card the runtime holds: each goes back to its resident once the lease has
// ended and the unit is positively stopped (takePendingRestore's held gate).
// The cards are emptied: no stop is in flight for them any more.
func (a *Arbiter) noteHeldRestores(unit, owner string, now time.Time) {
	for _, card := range a.heldCards(unit) {
		delete(a.heldEmptying, card)
		if c, ok := a.reg.Card(card); ok && c.ResidentModelKey() != "" {
			a.notePendingRestore(card, owner, now)
		}
	}
}

// claimReady reports whether a waiting claim may keep cards owed to it
// (operator 2026-11-14, "a cold card with work queued" is a fault: on 18:4x
// `excluded_runtime-deepseek` waited for the card-1, where a P4/P5 job ran, while the empty
// card-2 refused 31 waiting Persona-A P2 claims). A claim of a runtime that holds
// other cards keeps its own card (claimCard) and its held cards owed only while
// every one of them is takeable for it (cardTakeable); while one is busy with
// work it cannot take, it bars nothing and arms no yield, so the other cards
// serve other work. When that card frees, the work on the others finishes its
// job and yields by the ordinary rules (priority, then the band wait window).
// Every other claim is ready: a one-card claim waits on its own card's rules.
func (a *Arbiter) claimReady(c waitClaim, claimCard string, now time.Time) bool {
	held := a.heldCards(c.Unit)
	if len(held) == 0 {
		return true
	}
	for _, card := range append([]string{claimCard}, held...) {
		if !a.cardTakeable(card, c, now) {
			return false
		}
	}
	return true
}

// cardTakeable reports whether a claim can take card now or at its holder's
// next boundary: no live lease of another requester, or one that yields to the
// claim — weaker, or equal while parked idle or once the claim is past the
// band wait window — or the card's stop has shipped for this claim. A stronger
// holder, or an equal one running inside the bound, is work the claim cannot
// take. An unreadable card is not takeable.
func (a *Arbiter) cardTakeable(card string, c waitClaim, now time.Time) bool {
	if a.heldEmptying[card] == claimID(c.OwnerID, c.JobID) {
		return true
	}
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return false
	}
	for _, row := range rows {
		h := holderFromRow(row, card, a.liveness, a.hostram, now)
		if sameRequester(h.id, c.OwnerID) || !h.leaseLive(a.checkerFor(card), now) {
			continue
		}
		if higherPriority(c.Priority, h.priority) {
			continue
		}
		idle := h.role != "" && a.managedHolderIdle(h, now)
		if c.Priority == h.priority && (idle || a.claimStarved(c, now)) {
			continue
		}
		return false
	}
	return true
}
