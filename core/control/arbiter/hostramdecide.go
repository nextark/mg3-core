package arbiter

import (
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Where the ledger replaces INV-arbiter-12's blanket rule (INV-arbiter-13).
// Card-level rules are unchanged: VRAM floors, the excluded runtime's own card
// and its held cards exclusive, flips. A refusal is `host_lock` with its named
// why; a fit refusal names `host_ram_fit need=… reserved=… available=…`.

// ledgerExternalDecide admits a DECLARED external request. It is never refused
// merely because an excluded lease holds: only on a card an excluded runtime
// occupies, while the external runtime is being shut down, when it does not
// fit, or when it would take RAM an owed excluded claim needs.
//
// On an admit it carries the admission's fit line (the grant logs its figures
// as a refusal does, CORE_REQUESTS 2026-11-26 / AA-6): the ledger's exact
// need/reserved/available, prefixed host_ram_admitted on a fit that weighed
// RAM, host_ram_undeclared_need=0 where the request took no fit.
func (a *Arbiter) ledgerExternalDecide(req Request, now time.Time) (kind, why, fitLine string) {
	if a.excludedLeaseOn(req.Card, now) {
		return refusalKindHostLock, "excluded_card=" + req.Card, ""
	}
	if held := a.heldCardHolder(req.Card, now); held != "" {
		return refusalKindHostLock, held, ""
	}
	if rt, err := a.loadedExcludedRuntime(); err != nil {
		return refusalKindHostLock, "excluded_residency_unreadable", ""
	} else if rt != "" && a.servingCard(rt) == req.Card {
		return refusalKindHostLock, "excluded_loaded=" + rt, ""
	}
	if a.evicting {
		return refusalKindHostLock, "external_evicting", ""
	}
	l := a.buildLedger(now)
	cr := ramCredit{runtimes: a.replacedBy(req.Card, ""), owner: req.Owner}
	ok, reserved, available := l.fit(req.HostRAMBytes, cr)
	if !ok {
		return refusalKindHostLock, fitWhy(l, req.HostRAMBytes, reserved, available, cr), ""
	}
	// The host's turn (CO-66) in RAM: an owed excluded claim bars this
	// request only when the claim would not fit beside it.
	if c, owed := a.ledgerHostTurn(req, now, l); owed {
		card := a.servingCard(c.Unit)
		if fits, _, _ := l.withExternal(req.Owner, req.HostRAMBytes).fit(a.claimNeed(c), a.claimCredit(card, c)); !fits {
			return refusalKindHostLock, "excluded_claim_owed=" + c.OwnerID, ""
		}
	}
	if req.HostRAMBytes == 0 {
		// The zero-need admit took no fit; the line says so honestly.
		return "", "", "host_ram_undeclared_need=0"
	}
	return "", "", admittedFitLine(l, req.HostRAMBytes, reserved, available, cr)
}

// ledgerHostTurn reserves RAM for a standing excluded claim only when it
// can advance without the new borrower. Keep ordinary per-card claim order
// and the undeclared host-lock policy separate from this fit decision.
func (a *Arbiter) ledgerHostTurn(req Request, now time.Time, l *ramLedger) (waitClaim, bool) {
	row, own, err := a.store.ownerState(req.Owner)
	if err == nil && own && (req.JobID == "" || req.JobID == row.jobID) {
		return waitClaim{}, false
	}
	if a.undeclaredExternalLive(now) {
		return waitClaim{}, false // starting an excluded runtime requires the other holder to release
	}
	var best waitClaim
	found := false
	for _, card := range a.cards {
		c, ok := a.claimAgainst(card, req.Owner, now, func(c waitClaim) bool {
			if !a.excludedClaimOwed(c, req.Priority, now) || !a.excludedEntryAvailable(card, c, now) {
				return false
			}
			fit, _, _ := l.fit(a.claimNeed(c), a.claimCredit(card, c))
			return fit
		})
		if ok && (!found || c.Priority < best.Priority) {
			best, found = c, true
		}
	}
	return best, found
}

// An active competing holder cannot be counted as memory an excluded runtime can reclaim
// now. In particular an aged equal-band claim cannot cut an active coder.
func (a *Arbiter) excludedEntryAvailable(card string, c waitClaim, now time.Time) bool {
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return false
	}
	for _, row := range rows {
		h := holderFromRow(row, card, a.liveness, a.hostram, now)
		if !sameRequester(h.id, c.OwnerID) && h.leaseLive(a.checkerFor(card), now) &&
			(h.role == "" || !a.managedHolderIdle(h, now) || !a.cardTakeable(card, c, now)) {
			return false
		}
	}
	return true
}

// ledgerExcludedDecide admits an excluded runtime by the ledger: a declared
// external lease is a holder, not a refusal; an undeclared one still refuses
// (INV-arbiter-12). admitted is the need plus the growth reserved for every
// other holder: the start ticket's figure. On an admit it carries the
// admission's fit line beside it (AA-6): host_ram_admitted with the ledger's
// figures on a fit that weighed RAM, host_ram_undeclared_need=0 where the unit
// declared 0 and took no fit.
func (a *Arbiter) ledgerExcludedDecide(req Request, now time.Time) (kind, why string, stop *wire.RuntimeGrant, admitted int64, fitLine string) {
	if a.undeclaredExternalLive(now) {
		return refusalKindHostLock, "external_lease_live", nil, 0, ""
	}
	if a.evicting {
		return refusalKindHostLock, "external_evicting", nil, 0, ""
	}
	needed := append([]string{req.Card}, a.heldCards(req.Unit)...)
	if why := a.gpuWorkBlocks(needed, now); why != "" {
		// Only the external runtime on the cards the grant needs goes
		// (R1-c); its services on other cards stay up.
		if a.evictsUnleasedOn(needed) {
			return refusalKindHostLock, "external_evicting", nil, 0, ""
		}
		return refusalKindHostLock, why, nil, 0, ""
	}
	l := a.buildLedger(now)
	need := int64(0)
	if m, ok := a.reg.Model(req.Unit); ok {
		need = m.HostRAMBytes()
	}
	if need < 0 {
		return refusalKindHostLock, "host_ram_undeclared=" + req.Unit, nil, 0, ""
	}
	if need == 0 {
		// A managed unit that declares 0 host RAM (the zero-RAM spare,
		// operator ruling 2026-12-04) needs no fit: nothing loads the host's
		// RAM. Only its card's own rules can refuse it.
		if why, stop := a.heldCardsEmpty(req, now); why != "" {
			return refusalKindHostLock, why, stop, 0, ""
		}
		return "", "", nil, 0, "host_ram_undeclared_need=0"
	}
	cr := a.runtimeCredit(req.Card, req.Unit)
	ok, reserved, available := l.fit(need, cr)
	if !ok {
		// The unleased external runtime goes only when its usage makes the fit.
		why := fitWhy(l, need, reserved, available, cr)
		cr.evictWarm = true
		if fits, _, _ := l.fit(need, cr); fits && a.evictsUnleased() {
			return refusalKindHostLock, "external_evicting", nil, 0, ""
		}
		return refusalKindHostLock, why, nil, 0, ""
	}
	if why, stop := a.heldCardsEmpty(req, now); why != "" {
		return refusalKindHostLock, why, stop, 0, ""
	}
	// Preserve an explicitly shared host floor through root preflight as
	// well. If the host floor is larger, the ticket carries the difference.
	return "", "", nil, l.excludedStartFloor(need, reserved, cr), admittedFitLine(l, need, reserved, available, cr)
}

// admittedFitLine renders a fit admission's figures in the refusal line's own
// shape (fitWhy), prefixed host_ram_admitted so the granted line is greppable
// beside the refusal's (CORE_REQUESTS 2026-11-26, AA-6).
func admittedFitLine(l *ramLedger, need, reserved, available int64, cr ramCredit) string {
	figured := fitWhy(l, need, reserved, available, cr)
	return strings.Replace(figured, "host_ram_fit ", "host_ram_admitted ", 1)
}

// undeclaredExternalLive reports a live external lease that declared no need
// on any card: INV-arbiter-12's exclusion stands against it. An unreadable
// card reads as one.
func (a *Arbiter) undeclaredExternalLive(now time.Time) bool {
	for _, card := range a.cards {
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			return true
		}
		for _, row := range rows {
			if row.role != "" || row.hostRAMBytes > 0 {
				continue
			}
			if holderFromRow(row, card, a.liveness, a.hostram, now).leaseLive(a.checkerFor(card), now) {
				return true
			}
		}
	}
	return false
}

// gpuWorkBlocks names GPU work outside the managed runtimes that refuses an
// excluded admission under the ledger: any on a card it needs that no live
// lease there accounts for (the card's own rules decide a leased card), and
// any elsewhere that neither a live external lease on that card nor the
// external runtime up accounts for. An unobservable card reads as busy.
func (a *Arbiter) gpuWorkBlocks(needed []string, now time.Time) string {
	if a.blockingProcs == nil {
		return ""
	}
	need := map[string]bool{}
	for _, c := range needed {
		need[c] = true
	}
	warm := false
	if a.externalUp != nil {
		upProbe := a.externalUp
		isUp, err := a.hostMemo.askExternalUp(upProbe) // A6: one up-read per hold
		warm = err == nil && isUp
	}
	for _, card := range a.cards {
		// A6: each card's reading is this hold's picture, asked once per card.
		if n, err := a.hostMemo.askProcs(card, func() (int, error) { return a.blockingProcs(card) }); err == nil && n == 0 {
			continue
		}
		leased := a.leaseLiveOn(card, now, func(h *holder) bool { return need[card] || h.role == "" })
		if leased || (!need[card] && warm) {
			continue
		}
		return "gpu_work_observed"
	}
	return ""
}

// leaseLiveOn reports a live lease on card that keep accepts. An unreadable
// card reads as none (the caller then refuses on the work it sees).
func (a *Arbiter) leaseLiveOn(card string, now time.Time, keep func(*holder) bool) bool {
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return false
	}
	for _, row := range rows {
		h := holderFromRow(row, card, a.liveness, a.hostram, now)
		if h.leaseLive(a.checkerFor(card), now) && keep(h) {
			return true
		}
	}
	return false
}

// evictsUnleased starts the unleased external runtime's shutdown when it is up
// with no lease, and reports whether it still has to go (evictExternal). The
// RAM fit's eviction: its credit is the runtime's whole measured anon.
func (a *Arbiter) evictsUnleased() bool {
	if a.externalLeaseLive(a.now()) {
		return false
	}
	return a.evictExternal()
}

// evictsUnleasedOn is evictsUnleased for the external runtime's services on
// the given cards only (evictExternalOn).
func (a *Arbiter) evictsUnleasedOn(cards []string) bool {
	if a.externalLeaseLiveOn(cards, a.now()) {
		return false
	}
	return a.evictExternalOn(cards)
}
