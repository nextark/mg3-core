package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// Read-only claimable-remainders query (the D20 §3.4 arbiter seam behind
// INV-queue-16's card_free_window).
//
// Claimable reports, per card, "when could this card plausibly be claimed, and
// what stands in the way" — as DATA. It is strictly side-effect-free: it takes
// no lease, writes no row, purges no claim, and changes no decision. The
// INV-arbiter-1..12 behavior is byte-identical with or without this file (the
// existing arbiter suite pins that); the estimator (core/control/queue)
// turns the report into seconds windows and nothing reads it to decide
// anything.
//
// Honesty rules (failures.md Root 4: a fallback value must be distinguishable
// from a legitimate one; never fabricate a remainder):
//
//   - a condition nothing stands in the way of reads StateNone with a zero
//     remainder — REPORTED state ("the arbiter holds none of this"), not a
//     guess;
//   - a condition in effect reads StateActive with its bounded remainder;
//   - a condition the arbiter cannot bound or interpret reads StateUnreported
//     and its Secs is meaningless — never a fabricated zero;
//   - a card the arbiter would not decide for (not governed, or no configured
//     arbiter bounds: Acquire refuses it as no_card) reports Reported=false —
//     the whole report is unreported and every consumer fails open.

// Named states of a reported claimable-free condition.
const (
	// StateNone: nothing of this kind stands in the way (a reported absence).
	StateNone = "none"
	// StateActive: the condition is in effect; its remainder is bounded.
	StateActive = "active"
	// StateUnreported: the arbiter holds no state it can bound or interpret
	// for this condition. The remainder is unknown, never a zero.
	StateUnreported = "unreported"
)

// Remainder is one bounded blocking window's report as data. Secs is
// meaningful only when State is StateActive.
type Remainder struct {
	State string  `json:"state"`
	Secs  float64 `json:"secs"`
}

// FlipHysteresisState is the flip-hold report (INV-arbiter-5): the card's
// recent flip bars the opposite flip for the hold window. TimeToEligibleSecs
// is the hold window's remaining bound — the maximum, not a point: a
// provably-dead holder or resident-demand pressure (DemandPressure) unlocks
// the hold early, so a consumer must read it as a [0, r] bound.
type FlipHysteresisState struct {
	State              string  `json:"state"`
	TimeToEligibleSecs float64 `json:"time_to_eligible_secs"`
	DemandPressure     bool    `json:"demand_pressure"`
}

// DeferredRestoreState is the release-side restore report (INV-arbiter-5): a
// borrower's release defers the resident unit's restore ("unit not restarted
// after borrower release") exactly while the flip-hold window is open; the
// restore proceeds when the hold unlocks. RemainderSecs is that same hold
// window (reported for state displays; consumers that sum remainders must
// count the window once — see the estimator seam).
type DeferredRestoreState struct {
	State         string  `json:"state"`
	RemainderSecs float64 `json:"remainder_secs"`
}

// HostRAMState is the host-RAM mutex report (INV-arbiter-12): whether the
// global host-RAM exclusion lock is currently HELD (and by whom) and whether
// excluded demand is QUEUED behind it on this card. The lock is derived state
// (hostlock.go): held exactly while a live exclusion-class lease exists — it
// clears on lease release (after the holder's drain proof), verified owner
// death and lease expiry. It carries no remainder by construction (its length
// is the lease's, not a fixed window); a consumer that needs a bound must fail
// open while Held.
type HostRAMState struct {
	Held   bool   `json:"held"`
	HeldBy string `json:"held_by"`
	Queued int    `json:"queued"`
}

// ClaimableReport is one governed card's read-only claimable-free report.
type ClaimableReport struct {
	// Card is the exact governed card id (INV-arbiter-10: no aliasing).
	Card string `json:"card"`
	// Reported is false when the arbiter holds no reportable state for the
	// card (unknown/unbounded card or unreadable state): every consumer must
	// fail open and must not read the zero values below as measurements.
	Reported bool `json:"reported"`
	// Cooloff is the card-local refusal cooloff (INV-arbiter-10/11), derived
	// from the DURABLE waiting claims: a waiting claim is the refusal's
	// residue, and it expires under the refusal-freshness window, so the
	// claim's remaining freshness bound IS the cooloff remainder. StateNone
	// therefore means genuinely nothing is refusing (no live claim), never
	// "no data" (that is StateUnreported).
	Cooloff Remainder `json:"cooloff"`
	// Maintenance is the maintenance-window remainder. The arbiter owns no
	// maintenance-window state (no maintenance owner exists in this
	// contract), so its authoritative report is StateNone: nothing of this
	// kind stands in the way. When a maintenance owner lands, this is its
	// seam (the estimator's MaintenanceRemainderSecs).
	Maintenance Remainder `json:"maintenance"`
	// FlipHysteresis is the flip-hold barrier (INV-arbiter-5).
	FlipHysteresis FlipHysteresisState `json:"flip_hysteresis"`
	// DeferredRestore is the release-side restore state (INV-arbiter-5).
	DeferredRestore DeferredRestoreState `json:"deferred_restore"`
	// HostRAM is the host-RAM mutex state (INV-arbiter-12).
	HostRAM HostRAMState `json:"host_ram"`
}

// Claimable is the read-only claimable-remainders query for one card
// (INV-arbiter-1..12 read-only; it never mutates state or takes a lease).
// It is a thin wrapper over ClaimableAll for a single card, kept so its tests
// and the other per-card callers stand unchanged.
func (a *Arbiter) Claimable(card string) ClaimableReport {
	m := a.ClaimableAll()
	if rep, ok := m[card]; ok {
		return rep
	}
	return ClaimableReport{Card: card} // not in the result map: unreported
}

// ClaimableAll is the one arbiter call that reports every registry card's
// claimable-remainders in a single lock hold (A5/K4:
// the overview used to call Claimable once per card, so the global host-RAM
// lock scan and the residency probe ran once per card instead of once per
// view). Under the lock it reads everything that comes from the store and the
// arbiter's own fields, for every card, and notes whether the residency answer
// is needed (it is, only when no lease holds the host lock). It then releases
// the lock, asks the residency probe at most once, and fills that one answer
// into every card's report. The per-card remainders, and the card's own
// unreported/unreadable state, are computed exactly as the old per-card
// Claimable computed them — the all-cards call changes the number of lock
// holds and probe calls, never the answer for any card.
//
// Honesty is preserved card by card (the same rules as ClaimableReport):
//   - a card absent from the registry (a remote entry, or a card the
//     registry cannot name) is absent from the result (the caller treats its
//     absent entry as unreported);
//   - a registry card the arbiter does not govern is still REPORTED from its
//     own store rows, as long as the registry supplies its BOUNDS (the old
//     per-card Claimable gated on the registry's bounds, not the managed set —
//     INV-arbiter-7/10's no_card is an ACQUIRE-side answer, not a
//     claimable-side one);
//   - a registry card carrying NO bounds is absent (unreported): the old
//     per-card Claimable's `CardArbiterBounds` second value is the registry's
//     hasBounds, and a false gate answered the zero report;
//   - a card whose holder rows or claims are unreadable is Reported=false
//     (unreported, never a guessed zero);
//   - a probe error still reads Held with held_by "excluded_residency_unknown".
//
// claimableCardState is one registry card's reads for a ClaimableAll view:
// its bounds and the holder and claim rows the view loop took in the hold's
// first half, or its unreadable mark (: the view's host-lock scan below
// reuses the card's holder rows from this state, re-reading only a card the
// view did not cover).
type claimableCardState struct {
	bounds  config.ArbiterBounds
	rows    []leaseRow
	claims  []waitClaim
	readErr bool
}

func (a *Arbiter) ClaimableAll() map[string]ClaimableReport {
	cards := map[string]claimableCardState{}
	res := map[string]ClaimableReport{}
	holder := ""
	probeNeeded := false
	a.mu.Lock()
	a.beginHold()
	// The per-owner live-proof and row-read memos (hostRAMQueued) are touched
	// only on this display path: they are cleared at the take of this hold,
	// so the next hold re-proves every owner and re-reads every row — a holder
	// that died between holds is never served a stale proof (A5) and a row
	// written between holds is never served from the memo .
	a.ownerLiveMemo = nil
	a.ownerRowMemo = nil
	now := a.now()
	// The report covers every card the REGISTRY names (A5): the overview's
	// entries are registry card ids, and the old per-card Claimable gated on
	// the registry's BOUNDS — not on the arbiter's managed set — so a registry
	// card the arbiter does not govern was still reported from its own store
	// rows. The gate is the registry's `hasBounds` (CardArbiterBounds' second
	// value: any bound field set), NOT registry membership: a card present in
	// the registry but carrying no bounds stayed UNREPORTED — the zero report,
	// the caller's absent entry, never a fabricated empty remainder (A5's
	// re-application assumed reg.Cards() implied hasBounds; it does not).
	for _, card := range a.reg.Cards() {
		bounds, hasBounds := a.reg.CardArbiterBounds(card)
		if !hasBounds {
			continue // unreported: no bounds, no claimable state to report
		}
		st := claimableCardState{bounds: bounds}
		rows, err := a.store.holdersOnCard(card)
		if err != nil {
			st.readErr = true // unreadable holder state: unreported
		} else if claims, cerr := a.store.waitClaimsView(card, now, a.claimFresh(card)); cerr != nil {
			st.readErr = true // unreadable claim state: unreported
		} else {
			st.rows, st.claims = rows, claims
		}
		cards[card] = st
	}
	// The host-RAM lock is ONE global fact (INV-arbiter-12): the holder scan
	// runs once for the whole view (A5: it used to run once per card — the
	// 18:17 lock-up class), and the residency probe is needed only when no
	// lease holds the lock. The scan takes each card's holder rows from the
	// view's own reads : the view loop took
	// them moments ago in this same hold and the view writes no lease row, so
	// re-reading them from the store is work the view already paid. A card
	// the view did not cover (not a registry card, or left unreadable) is
	// read fresh, exactly as the decision path's hostLockHolder does.
	holder = a.hostLockHolderRows(now, a.cardHolderRows(cards))
	probeNeeded = holder == ""
	for card, st := range cards {
		if st.readErr {
			res[card] = ClaimableReport{Card: card} // unreported, never a guessed zero
			continue
		}
		rep := ClaimableReport{Card: card}
		rep.Cooloff, rep.Maintenance = a.claimableCooloff(st.claims, st.bounds.RefusalFresh, now)
		rep.FlipHysteresis, rep.DeferredRestore = a.claimableFlip(st.rows, st.claims, now)
		rep.HostRAM = a.hostRAMQueued(card, st.claims, now, st.bounds.RefusalFresh)
		if holder != "" {
			rep.HostRAM.Held, rep.HostRAM.HeldBy = true, holder
		}
		rep.Reported = true
		res[card] = rep
	}
	a.mu.Unlock()
	if probeNeeded {
		// The residency answer is ONE per view, not per card (A5): "which
		// excluded unit is up" does not depend on the card. It is asked at
		// most once, and NEVER under a.mu (a hung systemctl no longer
		// stalls a grant behind a display read). Its one answer fills every
		// card's report. res is this call's own map (no sharing after the
		// unlock), so the fill is plain. This path keeps the RAW probe seam
		// (not the hold's memo, A6): the memo belongs to a lock hold, and this
		// ask happens outside the lock — a concurrent decision hold must not
		// see this hold's picture.
		if a.excludedResidency != nil {
			runtime, err := a.excludedResidency()
			if err != nil {
				for card, rep := range res {
					if rep.Reported {
						rep.HostRAM.Held, rep.HostRAM.HeldBy = true, "excluded_residency_unknown"
						res[card] = rep
					}
				}
			} else if runtime != "" {
				for card, rep := range res {
					if rep.Reported {
						rep.HostRAM.Held, rep.HostRAM.HeldBy = true, runtime
						res[card] = rep
					}
				}
			}
		}
	}
	return res
}

// cardHolderRows is the ClaimableAll view's row provider for the host-lock
// scan : a card the view read serves its
// holder rows from the view's own reads (the store is not asked again), and
// a card the view did not cover — a registry card that is not governed, or a
// governed card the report loop left unreadable — falls back to the store, so
// the scan's answer is byte-identical to hostLockHolder's. It runs under
// a.mu, with the view.
func (a *Arbiter) cardHolderRows(cards map[string]claimableCardState) func(card string) ([]leaseRow, error) {
	return func(card string) ([]leaseRow, error) {
		if st, ok := cards[card]; ok && !st.readErr {
			return st.rows, nil
		}
		return a.store.holdersOnCard(card)
	}
}

// claimableCooloff reports the card-local refusal cooloff (INV-arbiter-10/11)
// and the maintenance window from the DURABLE waiting claims. The waiting claim
// is the refusal's durable residue and it expires under the refusal-freshness
// window (INV-arbiter-11), so the cooloff remainder is exactly the claim's
// remaining freshness bound:
//
//   - no live claim (none recorded, withdrawn, or expired under the window)
//     reads StateNone — a reported absence: genuinely nothing is refusing;
//   - a live claim within its freshness window reads StateActive with its
//     bounded remainder (the maximum across claims);
//   - a live claim whose remainder cannot be bounded — no wait-start anchor,
//     or no configured freshness window to expire under — reads StateUnreported
//     ("unbounded"), never a fabricated zero.
func (a *Arbiter) claimableCooloff(claims []waitClaim, freshSecs int, now time.Time) (cooloff, maintenance Remainder) {
	cooloff = Remainder{State: StateNone}
	fresh := time.Duration(freshSecs) * time.Second
	for _, c := range claims {
		if c.Withdrawn {
			continue // a withdrawn claim disappeared on cancel (INV-arbiter-11)
		}
		if c.WaitStart.IsZero() {
			// A waiting claim with no wait-start anchor is real demand whose
			// remainder cannot be bounded (e.g. a legacy row carried forward
			// by the schema migration).
			cooloff = Remainder{State: StateUnreported}
			break
		}
		if fresh <= 0 {
			// No configured freshness window: the claim never expires under
			// one, so its cooloff is unbounded, not zero.
			cooloff = Remainder{State: StateUnreported}
			break
		}
		rem := c.WaitStart.Add(fresh).Sub(now).Seconds()
		if rem <= 0 {
			continue // expired under the freshness window: no cooloff stands
		}
		if cooloff.State != StateActive || rem > cooloff.Secs {
			cooloff = Remainder{State: StateActive, Secs: rem}
		}
	}
	// The arbiter owns no maintenance-window state; its complete knowledge is
	// that none stands in the way (see ClaimableReport.Maintenance).
	return cooloff, Remainder{State: StateNone}
}

// claimableFlip reports the flip-hysteresis barrier and the deferred-restore
// state from the one flip-hold window (INV-arbiter-5): while a recorded
// holder's hold is open, the opposite flip is barred AND the release-side
// restore is deferred. Both aspects therefore report the same window. The
// view's claim set (the report loop's own read, filtered exactly like the
// fence read — waitClaimsView) carries the demand-pressure answer: the
// display path must not re-read the card's claims, and it must not purge
// them (the store-backed demandPressure's read PURGES aged claims — it could
// delete rows, fire the lapsed journal line and the hold-ended wake from a
// display poll; the view's "purges no claims" contract, this file, says
// otherwise — the savings review).
func (a *Arbiter) claimableFlip(rows []leaseRow, claims []waitClaim, now time.Time) (flip FlipHysteresisState, restore DeferredRestoreState) {
	held := false
	rem := 0.0
	for _, r := range rows {
		if r.flipHoldUntil.IsZero() || !now.Before(r.flipHoldUntil) {
			continue
		}
		held = true
		if d := r.flipHoldUntil.Sub(now).Seconds(); d > rem {
			rem = d
		}
	}
	if !held {
		return FlipHysteresisState{State: StateNone}, DeferredRestoreState{State: StateNone}
	}
	// demandPressure (a non-withdrawn waiting claim) unlocks the hold early
	// (INV-arbiter-5/11) — reported as data, never acted on here. The
	// answer comes from the view's own claim read (demandPressureOf — the
	// shared predicate, restore.go), never a second store read of a set
	// already in hand.
	flip = FlipHysteresisState{
		State:              StateActive,
		TimeToEligibleSecs: rem,
		DemandPressure:     demandPressureOf(claims),
	}
	restore = DeferredRestoreState{State: StateActive, RemainderSecs: rem}
	return flip, restore
}

// ownerLive re-verifies ONE host owner's identity against the kernel (the
// live-owner proof, INV-arbiter-1: a row's mere existence is not proof).
// It is memoized per owner for the current lock hold
// (A5/K1 — the queue's claims on a card all have one
// owner, so the old per-claim re-read cost 3.9 ms per card offline for 120
// claims against 0.09 ms with none): each DISTINCT owner is proven once per
// call. The memo is cleared at every take of a.mu (ClaimableAll), so a holder
// that dies between holds is re-proven fresh, and an unreadable owner stays
// not-live for the hold. It runs under a.mu.
func (a *Arbiter) ownerLive(card string, ownerID string, row leaseRow, now time.Time) bool {
	if v, ok := a.ownerLiveMemo[ownerID]; ok {
		return v
	}
	h := holderFromRow(row, card, a.liveness, a.hostram, now)
	live := h.liveNow(a.checkerFor(card))
	if a.ownerLiveMemo == nil {
		a.ownerLiveMemo = map[string]bool{}
	}
	a.ownerLiveMemo[ownerID] = live
	return live
}

// hostRAMQueued reports the host-RAM mutex's QUEUED half for one card
// (INV-arbiter-12): this card's non-withdrawn waiting claims whose owner is
// in the exclusion class and within the refusal-freshness window
// (INV-arbiter-11). Demand is authority only with a live owner proof: a
// claim whose owner carries no row is unknown demand, and a claim whose
// owner identity is unproven this cycle (PID gone, reused, or never
// recorded) is unproven demand — neither is authority (INV-arbiter-12), so
// neither is counted. The HELD half is filled by ClaimableAll from the one
// hostLockHolder answer and the one residency-probe answer. Each DISTINCT
// owner's row and proof is read once for the hold (ownerRow, ownerLive —
// ), not once per standing claim.
func (a *Arbiter) hostRAMQueued(card string, claims []waitClaim, now time.Time, freshSecs int) HostRAMState {
	st := HostRAMState{}
	for _, c := range claims {
		if c.Withdrawn {
			continue
		}
		if freshSecs > 0 && !c.WaitStart.IsZero() && !now.Before(c.WaitStart.Add(time.Duration(freshSecs)*time.Second)) {
			continue // expired claim: it no longer blocks admission (INV-arbiter-11)
		}
		row, ok, err := a.ownerRow(c.OwnerID)
		if err != nil || !ok {
			continue // unknown demand is not authority (INV-arbiter-12)
		}
		if !a.ownerLive(card, c.OwnerID, row, now) {
			continue // unproven demand is not authority (INV-arbiter-12)
		}
		if a.isExcluded(row.role) {
			st.Queued++
		}
	}
	return st
}

// ownerRow reads ONE distinct claim owner's lease row for the current lock
// hold : the store holds exactly one row per
// owner (INV-arbiter-9), so every standing claim of that owner shares the
// one point read — the old loop asked it once per claim, and the queue
// publishes one claim per queued job (~100 standing claims on a card, mostly
// from ONE owner), so a steady view paid ~100 reads of a row that exists
// once. The row is a pure function of the hold on this path: the view writes
// no lease row, and the memo is cleared at the take of a.mu (ClaimableAll),
// exactly like the ownerLive proof (A5) — a row written between holds is
// read fresh. An error is remembered like an answer: an unreadable owner
// stays unknown for the hold (unknown demand is not authority,
// INV-arbiter-12). It runs under a.mu, on the display path only.
func (a *Arbiter) ownerRow(ownerID string) (leaseRow, bool, error) {
	if v, ok := a.ownerRowMemo[ownerID]; ok {
		return v.row, v.found, v.err
	}
	row, found, err := a.store.ownerState(ownerID)
	if a.ownerRowMemo == nil {
		a.ownerRowMemo = map[string]ownerRowState{}
	}
	a.ownerRowMemo[ownerID] = ownerRowState{row: row, found: found, err: err}
	return row, found, err
}

// ownerRowState is one distinct owner's row read for the hold : the
// row (found = it exists), and the read's error — remembered like an answer,
// so an unreadable owner stays unknown for the hold.
type ownerRowState struct {
	row   leaseRow
	found bool
	err   error
}
