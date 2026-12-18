package arbiter

import (
	"sort"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Host-RAM exclusion lock lifecycle (INV-arbiter-12).
//
// The lock is DERIVED state, never a latch: it is held exactly while an
// exclusion-class LEASE is live ("while the exclusion is blocked, admission is
// refused on ALL cards"). The previous implementation latched a per-arbiter
// string at every excluded grant and never cleared it, so one excluded grant
// refused every later non-excluded admission forever (INV-arbiter-12 behavior
// defect). Deriving the held state from the durable lease rows each decision
// cycle makes every lease-end path a clear path by construction — there is no
// event left to miss.
//
// Held (a live exclusion-class lease) is the conjunction of exactly the
// contract's live-lease facts:
//   - the row's RECORDED UNIT is in the configured exclusion class
//     (INV-arbiter-12: absent the config entry the class does not exist; the
//     unit is the row's role/unit column — "the lease's own recorded unit",
//     which recordedUnit() fills from the request's queue-published Unit);
//   - the lease is not RELEASED (INV-arbiter-5: a released row persists only
//     as the flip-hold anchor; INV-arbiter-11's "a live PID alone cannot keep
//     a withdrawn claim alive" applied to the holder);
//   - the lease is within its bounded TTL (INV-arbiter-9: past expiry it is
//     expired, not an open-ended grant);
//   - the recorded owner identity verifies live this cycle (INV-arbiter-1:
//     PID + start-ticks, active phase — a heartbeat alone is never liveness).
//
// The clear paths (each one is a lease-end fact above, POS+NEG tested in
// arbiter12b_test.go):
//   - lease release — the holder's Release (which the caller issues after its
//     positive drain proof; INV-execution-4/6 "drain proving the host-RAM
//     release");
//   - verified owner death — the recorded identity no longer matches the live
//     process (or renewal is stale past the heartbeat bound, INV-arbiter-8);
//   - lease expiry — the bounded TTL elapses (INV-arbiter-9).
//
// The lock's serialization scope is exactly the contract's (D19 host-lock
// block): it precedes every card lock and serializes admission, internal
// card-swap transactions (a swap's transient drain fence is never observable
// as host-RAM ownership) and the exclusion holder's renewals; a refusal for
// unproven host admission is reported as `host_ram_busy`, never attributed to
// another borrower.

// hostLockHolder returns the owner id of the live exclusion-class lease that
// holds the global host-RAM lock ("" = the lock is free). It is recomputed
// from the durable lease rows on every call — the arbiter is a decision core
// driven by its caller's cycle, and the holder can die or release between any
// two calls, so no value is ever cached.
func (a *Arbiter) hostLockHolder(now time.Time) string {
	return a.hostLockHolderRows(now, a.store.holdersOnCard)
}

// hostLockHolderRows is hostLockHolder with the row source moved to rowsOf:
// the claimable view's scan serves each
// card's holder rows from the view's own reads (cardHolderRows — the view
// loop took them in the same hold and the view writes no lease row, so the
// store's answer at this moment is unchanged) and asks the store only for a
// card the view did not cover. The row walk, the liveness proof and the
// winner rule are hostLockHolder's, untouched — only the row source moves.
func (a *Arbiter) hostLockHolderRows(now time.Time, rowsOf func(card string) ([]leaseRow, error)) string {
	best := ""
	var bestStart time.Time
	for _, card := range a.cards {
		rows, err := rowsOf(card)
		if err != nil {
			continue // unreadable rows prove no holder; admission then gates on the card view
		}
		for _, row := range rows {
			// The class is the LEASE'S OWN RECORDED UNIT (the row's role/unit
			// column — INV-arbiter-12's row-side source; never a wire-body
			// role hint, which the fresh-request path refuses to consult).
			if !a.isExcluded(row.role) {
				continue // the exclusion class is a config fact (INV-arbiter-12)
			}
			h := holderFromRow(row, card, a.liveness, a.hostram, now)
			if !h.leaseLive(a.checkerFor(card), now) {
				continue // released / expired / dead: the lease is not live
			}
			// Deterministic pick under corrupt multi-holder state: the oldest
			// live excluded lease (the same winner rule the card view uses).
			if best == "" || h.start.Before(bestStart) {
				best, bestStart = h.id, h.start
			}
		}
	}
	return best
}

// HostLockLease names the live exclusion-class lease that holds the host-RAM
// lock, on whichever card it sits: its runtime key and the lease's admitted
// priority. ok is false when no live excluded lease holds it (the lock can
// still refuse on unproven admission: a unit that kept the RAM past its
// lease, observed GPU work). A refused requester's `host_ram_busy` answer
// names this holder: D19's "never attributed to another borrower" is about
// not blaming an external borrower; a managed runtime that really holds the
// lock is the truth, and the card the requester asked for may hold nothing.
func (a *Arbiter) HostLockLease() (runtime string, priority int, ok bool) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	owner := a.hostLockHolder(a.now())
	if owner == "" {
		return "", 0, false
	}
	row, found, err := a.store.ownerState(owner)
	if err != nil || !found {
		return "", 0, false
	}
	return row.role, row.priority, true
}

// THE RAM ITSELF (2026-11-02, the original's external_allowed/profile_s_allowed): a
// lease is a claim about RAM, not the RAM. These host facts complete the
// exclusion for UNDECLARED work (since 2026-11-14 declared work shares the host
// by the ledger instead: ledger.go, hostramdecide.go, INV-arbiter-13):
//   - an excluded unit that is not positively stopped refuses every other
//     admission, whatever the lease rows say (a lease can expire, or its owner
//     die, while the unit still holds the RAM);
//   - a live external lease on ANY card refuses an excluded admission, because
//     the host's RAM is shared across cards;
//   - an external runtime still up with no lease is shut down, not waited for
//     (operator 2026-11-02: Comfy is fully down during an excluded runtime work, no exceptions,
//     as the original's prepare_profile_s did). It must happen before the grant, whose
//     VRAM proof cannot pass while Comfy holds the card. The unit's root preflight
// keeps it down for the unit's whole life (the excluded-runtime admission). This is
//     the blanket rule's whole-runtime stop; under the ledger (INV-arbiter-13)
//     GPU work on a needed card evicts only the Comfy on those cards
//     (SetCardEviction, 2026-11-17);
//   - any other GPU work on ANY card refuses it.
// Unknown is refused: an unreadable fact never admits.

// SetExternalEviction wires the external runtime the exclusion shuts down: up
// reports whether it is positively down, stop shuts it down and returns when done.
func (a *Arbiter) SetExternalEviction(up func() (bool, error), stop func()) {
	a.externalUp, a.externalStop = up, stop
}

// SetCardEviction wires the per-card eviction (2026-11-17, R1-c): on reports
// whether the external runtime computes on any of the cards, stopOn stops only
// its services there. A grant that needs a card the external runtime holds
// evicts it from those cards alone, the rule the an excluded runtime preflight keeps for its
// profile's cards (the excluded-runtime admission, c2bf72c); the card-2's image Comfy stays
// up when only the card-1's is in the way.
func (a *Arbiter) SetCardEviction(on func(cards []string) (bool, error), stopOn func(cards []string)) {
	a.externalOn, a.externalStopOn = on, stopOn
}

// evictExternal reports whether the whole external runtime still has to go,
// starting its one stop if none is running (evict). Its up read is the hold's
// picture (A6: one ask per hold).
func (a *Arbiter) evictExternal() bool {
	if a.externalUp == nil {
		return false
	}
	up := a.externalUp
	return a.evict(func() (bool, error) { return a.hostMemo.askExternalUp(up) }, a.externalStop)
}

// evictExternalOn is evictExternal for the external runtime's services on the
// given cards only; with no per-card seam nothing is evicted. The up read is
// the hold's picture keyed by the card SET (A6: a hold that asks {A,B} twice
// — e.g. a fit miss and an owed-claim check — pays the probe once).
func (a *Arbiter) evictExternalOn(cards []string) bool {
	if a.externalOn == nil {
		return false
	}
	var stop func()
	if a.externalStopOn != nil {
		stop = func() { a.externalStopOn(cards) }
	}
	on := a.externalOn
	return a.evict(func() (bool, error) {
		return a.hostMemo.askOnCards(a.cardsKey(cards), func() (bool, error) { return on(cards) })
	}, stop)
}

// cardsKey is the canonical memo key for a card set (A6): sorted and joined,
// so the same set asks once whatever order or duplicates the caller passed.
func (a *Arbiter) cardsKey(cards []string) string {
	sorted := append([]string(nil), cards...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

// evict reports whether what up reads still has to go, starting its one stop
// if none is running. Unknown reads as up and stops nothing. The decision lock
// is released during the stop, and a.evicting closes the window a fresh
// external lease would otherwise have.
func (a *Arbiter) evict(up func() (bool, error), stop func()) bool {
	isUp, err := up()
	if err != nil {
		return true
	}
	if !isUp {
		return false
	}
	if !a.evicting && stop != nil {
		a.evicting = true
		go func() {
			stop()
			a.mu.Lock()
			a.beginHold()
			a.evicting = false
			a.mu.Unlock()
		}()
	}
	return true
}

// SetExcludedResidencyProbe wires the excluded-unit residency truth (wiring.go).
func (a *Arbiter) SetExcludedResidencyProbe(fn func() (string, error)) {
	a.excludedResidency = fn
}

// loadedExcludedRuntime asks the hold's residency picture once (A6): the
// decision-path callers (decision, hostramdecide, ledger, heldcards, hostlock)
// all share the one answer per lock hold; the A5 claimable path keeps the raw
// seam (it runs outside the lock). No probe means no such units exist.
func (a *Arbiter) loadedExcludedRuntime() (string, error) {
	if a.excludedResidency == nil {
		return "", nil
	}
	return a.hostMemo.askResidence(a.excludedResidency)
}

// externalLeaseLive reports a live external lease on any card. An unreadable
// card reads as live.
func (a *Arbiter) externalLeaseLive(now time.Time) bool {
	return a.externalLeaseLiveOn(a.cards, now)
}

// externalLeaseLiveOn applies the same live/unknown authority rule to an exact
// set of cards. Scoped eviction must not be barred by an unrelated peer lease.
func (a *Arbiter) externalLeaseLiveOn(cards []string, now time.Time) bool {
	for _, card := range cards {
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			return true
		}
		for _, row := range rows {
			if row.role != "" {
				continue
			}
			if holderFromRow(row, card, a.liveness, a.hostram, now).leaseLive(a.checkerFor(card), now) {
				return true
			}
		}
	}
	return false
}

// gpuWorkObserved reports GPU work outside the managed runtimes on any card. An
// unobservable card reads as busy.
func (a *Arbiter) gpuWorkObserved() bool {
	if a.blockingProcs == nil {
		return false
	}
	for _, card := range a.cards {
		// A6: the card's reading is this hold's picture of it, asked once per
		// card (a card an earlier scan in the same hold already read is not
		// forked for again).
		if n, err := a.hostMemo.askProcs(card, func() (int, error) { return a.blockingProcs(card) }); err != nil || n > 0 {
			return true
		}
	}
	return false
}

// orphanExcludedStop mints the stop of an excluded unit no live lease accounts
// for, riding the refusal it caused, so a waiting admission clears the way
// instead of waiting on a unit nobody will stop. A live lease owns its own unload.
func (a *Arbiter) orphanExcludedStop(req Request, now time.Time) *wire.RuntimeGrant {
	if a.isExcluded(req.Unit) || a.hostLockHolder(now) != "" {
		return nil
	}
	runtime, err := a.loadedExcludedRuntime()
	if err != nil || runtime == "" {
		return nil
	}
	for _, card := range a.cards {
		if c, ok := a.reg.Card(card); ok && c.Serves(runtime) {
			// A record the registry cannot mint rides one named journal
			// line (Reviewer blocker 4); the refusal's outcome is unchanged.
			g, why := a.runtimeRecord(card, runtime, wire.RuntimeDecisionStop, req.Owner, req.JobID,
				now.Add(time.Duration(restoreActuationWindowSecs)*time.Second), nil)
			if g == nil {
				a.leaseEvent(card, &holder{id: req.Owner}, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
			} else {
				// ROW L52: the arbiter's OWN stop of the excluded unit is on
				// record (stoprecord.go).
				a.noteStoppedUnit(card, g.Runtime, g.GrantID, g.JobID, now)
			}
			return g
		}
	}
	return nil
}

// hostLockSpares reports whether a managed request runs beside the host-RAM
// exclusion instead of waiting for it (operator 2026-11-06: "excluded_runtime may prevent
// persona_a from getting a ram lease on either card but excluded_runtime does not need both
// cards"; "excluded_runtime should not prevent an LLM loaded on card-1"). It does when it
// rides the runtime its card already has loaded, on a card no live excluded
// lease holds: nothing loads, so the host's RAM does not move. An unnamed
// borrower (an external renderer such as Persona-A) never does, nor a request that
// would load or swap a runtime, nor one naming an excluded unit, nor anything on
// the exclusion's own card. With no runtime report nothing is spared.
func (a *Arbiter) hostLockSpares(card, unit string, now time.Time) bool {
	if unit == "" || a.isExcluded(unit) || a.loadedRuntimeKey(card) != unit {
		return false
	}
	// A card an excluded runtime holds besides its own is that runtime's while
	// its lease lives or its unit is not positively stopped (heldcards.go).
	return !a.excludedLeaseOn(card, now) && a.heldCardHolder(card, now) == ""
}

// zeroRAMSpares reports whether a managed request whose registry declaration is
// `host_ram_bytes: 0` runs beside a live host-RAM exclusion instead of waiting
// for it (operator ruling 2026-12-04: "model-1 does not require RAM afaik" — the
// blanket rule must not refuse a zero-RAM managed model because an exclusion
// lives on the OTHER card). It does when the request names a MANAGED UNIT that
// is not exclusion-class, declares 0, and the card is neither the exclusion's
// own entry nor one of its held cards: the load moves no host RAM the
// exclusion needs. The unit requirement is what makes the figure unambiguous:
// validateHostRAM requires every unit model to declare, so a unit model's 0 is
// an explicit declaration that the runtime needs no host RAM, while a model
// with no unit declares nothing and keeps INV-arbiter-12's blanket rule. A
// non-zero declaration keeps the blanket rule until the deferred "by fit"
// ruling lands as its own packet.
func (a *Arbiter) zeroRAMSpares(card, unit string, now time.Time) bool {
	if unit == "" || a.isExcluded(unit) {
		return false
	}
	if a.reg.ManagedUnits()[unit] == nil {
		return false
	}
	m, ok := a.reg.Model(unit)
	if !ok || m.HostRAMBytes() != 0 {
		return false
	}
	// A card an excluded runtime holds besides its own is that runtime's while
	// its lease lives or its unit is not positively stopped (heldcards.go), and
	// the exclusion's own entry card is never spared (hostLockSpares' rule).
	return !a.excludedLeaseOn(card, now) && a.heldCardHolder(card, now) == ""
}

// excludedLeaseOn reports a live exclusion-class lease on one card (the
// hostLockHolder rule, card-local). An unreadable card reads as holding one.
func (a *Arbiter) excludedLeaseOn(card string, now time.Time) bool {
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return true
	}
	for _, row := range rows {
		if !a.isExcluded(row.role) {
			continue
		}
		if holderFromRow(row, card, a.liveness, a.hostram, now).leaseLive(a.checkerFor(card), now) {
			return true
		}
	}
	return false
}

// hostLockYield finds the waiting demand a renewing holder must yield the host
// to, across every card: the host lock refuses other cards' work, so same-card
// demand alone cannot see it. An excluded holder yields to stronger work, and
// when idle to equal work too (the idle-flip rule: an idle cache never blocks a
// render), but never to work the exclusion does not hold back (hostLockSpares):
// its yield would free nothing that work waits for. An external holder yields to
// stronger excluded demand (the original's guard_external_renew).
//
// Under the ledger (INV-arbiter-13) a pair the ledger weighs — an excluded
// holder against a DECLARED external claim, a DECLARED external holder against
// an excluded claim — yields only when the claim does not fit now and the
// holder's release makes it fit: it is waiting on the RAM this holder holds,
// and on nothing else this holder could free. Undeclared pairs keep the
// blanket rule. A two-card claim that is not ready arms nothing (claimReady).
func (a *Arbiter) hostLockYield(owner string, h *holder, now time.Time) (waitClaim, bool) {
	excluded := h.isHostExcluded()
	if !excluded && h.role != "" {
		// A managed holder answers the host lock only on a card an excluded
		// runtime holds besides its own (heldcards.go).
		return a.heldCardYield(owner, h, now)
	}
	idle := excluded && a.managedHolderIdle(h, now)
	var l *ramLedger
	ledger := func() *ramLedger {
		if l == nil {
			l = a.buildLedger(now)
		}
		return l
	}
	var best waitClaim
	found := false
	for _, card := range a.cards {
		claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
		if err != nil {
			continue
		}
		for _, c := range claims {
			if sameRequester(c.OwnerID, owner) || c.Withdrawn || !a.claimReady(c, card, now) {
				continue // the holder's own requester's claims are its batch
			}
			if excluded && a.hostLockSpares(card, c.Unit, now) {
				continue
			}
			stronger := higherPriority(c.Priority, h.priority)
			counts := stronger && a.isExcluded(c.Unit)
			if excluded {
				counts = stronger || (idle && c.Priority == h.priority)
			}
			if counts && a.ledgerWeighs(h, c) {
				counts = a.ramYieldOwed(ledger(), card, c, h)
			}
			if counts && (!found || c.Priority < best.Priority) {
				best, found = c, true
			}
		}
	}
	return best, found
}

// ledgerWeighs reports whether a holder and a waiting claim are a pair the
// ledger weighs instead of the blanket rule (INV-arbiter-13): an excluded
// holder and a declared external claim, or a declared external holder and an
// excluded claim. Off without the ledger.
func (a *Arbiter) ledgerWeighs(h *holder, c waitClaim) bool {
	if !a.ledgerOn() {
		return false
	}
	if h.isHostExcluded() {
		return c.Unit == "" && c.HostRAMBytes > 0
	}
	return h.role == "" && h.hostRAMBytes > 0 && a.isExcluded(c.Unit)
}

// liveOwnerProof formats a holder's live owner proof (INV-arbiter-12's typed
// demand row: "resident unit + job id + live owner proof"): the recorded owner
// identity facts that were just re-verified against the kernel. The proof is
// opaque data — consumers compare it, never interpret it (INV-config-5).
func liveOwnerProof(pid int, startTicks int64) string {
	return sprintf("pid:%d:start:%d", pid, startTicks)
}

// hostRAMOwner is the live exclusion-class lease holder's identity as demand
// authority (INV-arbiter-12's "resident unit + job id + live owner proof").
// Owner is the lease owner behind the unit's demand; PID is its recorded owner
// pid; Proof is the live owner proof (the INV-arbiter-1 identity facts). All
// fields are empty/zero when no live excluded lease owner exists — unknown or
// unproven demand is not authority.
type hostRAMOwner struct {
	Owner string
	PID   int
	Proof string
}

// demandHolder resolves the live exclusion-class lease holder whose demand a
// waiting job's typed row backs (INV-arbiter-12 / INV-execution-6). The proof
// is re-verified here (never carried over from a previous cycle): it reports
// the recorded owner identity that leaseLive just matched against the kernel.
func (a *Arbiter) demandHolder(now time.Time) hostRAMOwner {
	for _, card := range a.cards {
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			continue
		}
		for _, row := range rows {
			// The class is the LEASE'S OWN RECORDED UNIT (see hostLockHolder).
			if !a.isExcluded(row.role) {
				continue
			}
			h := holderFromRow(row, card, a.liveness, a.hostram, now)
			if !h.leaseLive(a.checkerFor(card), now) {
				continue
			}
			return hostRAMOwner{
				Owner: h.id,
				PID:   h.claimedPID,
				Proof: liveOwnerProof(h.claimedPID, h.claimedStartTicks),
			}
		}
	}
	return hostRAMOwner{}
}

// DemandHolder is the read-only identity accessor behind the control wiring's
// demand-ledger lease client (INV-arbiter-12 / INV-execution-6): it resolves
// the live owner proof behind a waiting job's demand from the live
// exclusion-class lease owner — the lease owner behind the unit's demand. It
// returns empty owner/proof when no live excluded lease owner exists (unknown
// or unproven demand is not authority: the row is never published and never
// counted). Like Claimable it is strictly side-effect-free.
func (a *Arbiter) DemandHolder() (owner string, ownerPID int, proof string) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	d := a.demandHolder(a.now())
	return d.Owner, d.PID, d.Proof
}
