package arbiter

import "time"

// The managed boundary's two hands (llmbatch.go).
//
// The LLM side of group.go. A render batch is not cut by an equal refinement
// stream (group.go); a refinement batch already queued is not cut by an equal
// render (this file). Operator 2026-11-11: "if there was a next one in the
// queue there should have not happened an unload"; "always group the loaded
// model of same prio ... The only exception would be coder".
//
// THE EXTERNAL BOUNDARY GRACE (operator ruling 2026-12-13). A managed holder
// that is not a coder turn owes its card at its job boundary to:
//   - an equal CODER claim (coderClaim), AT ONCE — no period check (ruling 1:
//     "a queued P1 coder/chat claim takes the card at a managed non-coder
//     holder's boundary at once");
//   - an equal EXTERNAL (persona_a, Unit == "") claim ONLY when no P1
//     coder/chat claim stands AND the holder's boundary has stood for the
//     card's persona_a grace (60 s on the card-1, 120 s on the card-2, helpers.go
//     cardExternalBoundaryGrace) — the clock runs from the holder's boundary
//     moment (renew.go notes it at the renewal naming no job or a new job),
//     never from a claim's arrival (ruling 2; the earlier "double the card-2"
//     instruction is SUPERSEDED, 120 s is final).
//
// The band-window STARVATION path is REMOVED from this predicate (ruling 3:
// "the fairness doesn't apply to persona_a"): a persona_a claim must NEVER take a
// managed holder's card through the band window — only through the coder hand
// or the grace above. It still stands for the OTHER weighings (the external
// holder's own boundary, group.go boundaryDemand; the host lock, hostturn.go;
// the held cards, heldcards.go; the restore debt, restore.go; the acquire
// waiter bar, decision.go externalStarved) — the ruling is about the managed
// boundary only. A STRICTLY STRONGER claim still yields at once
// (strongerDemand, untouched).
//
// The rule is one predicate (managedBoundaryDemand) at one place: the holder's
// boundary. The batch keeps its card by not yielding it; its next job joins
// the holder's live lease (the slot's warm window) and asks nobody.
//
// The 2026-11-09 rule it amends for one case: a managed job that is not a
// coder turn hands the card to an equal external claim at its boundary when
// nothing more of its runtime's work is queued (the "nothing queued behind
// it" branch). That branch now also owes the persona_a grace: the hand is
// immediate only once the boundary has stood for the card's grace window.
// Taking the persona_a hand out is making the persona_a branch report false.

// managedBoundaryDemand returns the claim a managed holder that is not a coder
// turn owes the card to at its job boundary, per the 2026-12-13 ruling: an
// equal coder claim at once, or an equal external claim once no P1
// coder/chat claim stands and the holder's boundary grace has run.
func (a *Arbiter) managedBoundaryDemand(card string, h *holder, job string, now time.Time) (waitClaim, bool) {
	return a.claimAgainst(card, h.id, now, func(c waitClaim) bool {
		if c.Priority != h.priority {
			return false
		}
		if c.Unit != "" {
			// A managed equal claim: the coder's hand (ruling 1). A
			// NON-coder managed claim is the holder's own batch — it
			// keeps the card (rule M); it is never a boundary demand.
			return a.coderClaim(c)
		}
		// An equal external (persona_a) claim: ruling 3 removed the
		// starvation path — the ONLY persona_a hands are this one and the
		// coder hand above. It stands only when no P1 coder/chat claim
		// stands (ruling 2) and the boundary grace has run.
		return a.equalExternalBoundaryReady(card, h, now)
	})
}

// equalExternalBoundaryReady is shared by managed renewal and external
// acquisition, including the idle-flip and batch-leaver paths.
func (a *Arbiter) equalExternalBoundaryReady(card string, h *holder, now time.Time) bool {
	boundary, ok := a.boundarySince[h.id]
	return ok && !now.Before(boundary.Add(a.cardExternalBoundaryGrace(card))) &&
		!a.p1CoderClaimStands(card, now)
}

// p1CoderClaimStands reports whether a P1 coder/chat claim stands on card:
// a non-withdrawn managed claim of band 1 whose job the queue's coder-turn
// reporter names (coderturn.go). It is the persona_a hand's negative condition
// (ruling 2: an equal persona_a claim waits while a P1 coder/chat claim stands).
// An unreadable claim set cannot authorize an external handoff.
func (a *Arbiter) p1CoderClaimStands(card string, now time.Time) bool {
	claims, err := a.store.waitClaimsView(card, now, a.claimFresh(card))
	if err != nil {
		return true
	}
	for _, c := range claims {
		if !c.Withdrawn && c.Priority == 1 && c.Unit != "" && a.managedGrace(c.JobID) {
			return true
		}
	}
	return false
}

// THE RANK (operator 2026-12-14): one internal number decides EVERY hand-off.
//
//	rank = priority*10 + (external ? 5 : 0)      // P0=0, LLM P1=10, persona_a P1=15, P2 LLM=20 ...
//
// Lower = more urgent. The ×10 spacing leaves room for the half-band: an
// EXTERNAL (unit-less, persona_a) request of a band ranks HALF a band BELOW the
// managed one (LLM P1=10 beats persona_a P1=15; persona_a P1=15 still beats LLM P2=20).
// This REPLACES the whole family of persona_a/LLM special cases the arbiter used
// to carry — the coder-at-once hand, the "equal external waits / equal managed
// takes" table, the persona_a-fairness-removed exception and the P1-only carry.
// One comparison answers every question the table answered (docs/an internal design note
// "One rank, one comparison", GRACE §3.1).
const rankBandStep = 10

// rankOf is one requester's internal rank (Request side).
func rankOf(req Request) int {
	if req.Unit == "" {
		return req.Priority*rankBandStep + 5
	}
	return req.Priority * rankBandStep
}

// holderRank is the internal rank of a holder/claim side: the same ×10 +
// half-band rule (group.go waitClaim, release.go holder).
func holderRank(unit string, priority int) int {
	if unit == "" {
		return priority*rankBandStep + 5
	}
	return priority * rankBandStep
}

// keepReleasedExternalGrace transfers the original timestamp after a successful
// release, for the card's keep-warm hand-off wait (operator 2026-12-14: "the 120s
// is the standard hand-off wait, from WHEN THE JOB FINISHES"). It fires for EVERY
// non-yielded release — managed AND persona_a alike (the rank model removed the
// managed-only gate) — and records the released holder's RANK so the acquire
// decision can weigh the requester against it (releaseGraceHolds). A release
// without a park is itself the observed boundary, so the carry is bounded by the
// holder's own boundary moment: a job that never parked carries release+grace, a
// parked holder carries its last boundary. The window is never silently extended.
func (a *Arbiter) keepReleasedExternalGrace(card string, rank int, boundary, now time.Time) {
	if boundary.IsZero() {
		boundary = now
	}
	until := boundary.Add(a.cardExternalBoundaryGrace(card))
	if !now.Before(until) {
		return
	}
	if a.releasedExternalUntil == nil {
		a.releasedExternalUntil = make(map[string]time.Time)
	}
	if a.releasedExternalBand == nil {
		a.releasedExternalBand = make(map[string]int)
	}
	if until.After(a.releasedExternalUntil[card]) {
		a.releasedExternalUntil[card] = until
		a.releasedExternalBand[card] = rank
	}
}

// releaseGraceHolds reports whether the card's released-holder grace (the
// keep-warm hand-off wait, releasedExternalUntil) keeps this requester off the card
// now. It is the acquire-side weighing of the carry: the window is the card's
// persona_a boundary grace (120 s card-2 / 60 s card-1), and it runs from WHEN THE JOB
// FINISHES.
//
// The rank model (operator 2026-12-14) is the WHOLE rule — one comparison:
//
//	a requester whose rank is STRICTLY WEAKER than the released holder's (its
//	rank is LARGER) waits the window out; everyone else takes the card at once.
//
// The operator's "one exception" — an equal P1 persona_a does NOT hold a P1 LLM —
// is NOT carved here: it EMERGES from the rank. The LLM P1 (rank 10) is stronger
// than the persona_a P1 (rank 15) it follows (10 <= 15), so it takes the card at
// once with no special case. The other emergent answers:
//   - a strictly stronger requester (smaller rank) switches at once (P1 never
//     waits for P2 — the model-switch economy);
//   - an EQUAL rank (equal managed, or an equal external of the same band as the
//     released holder) is not stronger, so it takes the card at once;
//   - an equal-band EXTERNAL is half a band weaker than an equal-band MANAGED
//     holder, so after a MANAGED job ends an equal external persona_a waits (it is
//     weaker) — the live boundary grace's own law, now emergent.
//
// Two exemptions keep the wait from wedging, exactly as before:
//   - the loaded runtime's OWN work is never held (adoptsResident /
//     runsLoadedModel — the grace bars the FLIP, not the runtime's own work);
//   - a standing flip cool-off keeps its own answer (the cool-off's `why=` line
//     stays the answer, D22): the carry never preempts it.
func (a *Arbiter) releaseGraceHolds(req Request, now time.Time) bool {
	left := a.releasedExternalUntil[req.Card].Sub(now)
	if left <= 0 {
		return false
	}
	releasedRank, ok := a.releasedExternalBand[req.Card]
	if !ok {
		return false
	}
	// The runtime's own work is never held: a warm adopt or a demand on the
	// loaded runtime runs ON the resident — nothing flips, nothing wedges.
	if a.adoptsResident(req.Card, req) || a.runsLoadedModel(req) {
		return false
	}
	// THE ONE COMPARISON: a strictly weaker rank (larger number) waits; an equal
	// or stronger rank (the model-switch economy, and the emergent P1-persona_a-vs-
	// P1-LLM exception) takes the card at once.
	if !higherPriority(releasedRank, rankOf(req)) {
		return false
	}
	// Defer to a standing flip cool-off: its own refusal is the answer (D22).
	if !a.coolOffUntil(req.Card, req.Priority, req.Unit == "", now).IsZero() {
		return false
	}
	// A strictly weaker rank waits the window out.
	return true
}
