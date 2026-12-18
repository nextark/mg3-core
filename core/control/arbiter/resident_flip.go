package arbiter

// resident_flip.go — the resident flip's state (the turn-taking the retired arbiter's acquire owned: gpu_arbiter `stop_q6_and_prove_free` / `_stop_resident` — that code is the spec). One concern per file: the flip
// hold's remaining window, the resident's armed/pending state, and the
// side-effect-free legacy lease read.
//
// The flip's shape (ported): when a card's managed resident holds the VRAM
// and a requester's turn arrives, the arbiter STOPS the resident and tells
// the requester "go for it" — ONE grant family: the stop decision rides the
// grant's Result (the gateway's existing forwardDecision ships it to the
// execution plane), the requester's instructed retry lands after the
// teardown, and that grant carries stopped_units so the release-side restore
// brings the resident back. The requester still verifies VRAM before use —
// the retired surface's own rule ("verify rather than trust").

import (
	"time"
)

// adoptsResident reports whether this request is the WARM ADOPT (the ported / rule: "A loaded Q6 can be adopted without reloading; residency itself is not activity"): the request's own
// declared demand (Request.Unit — the MODEL/DEVICE axis declared at the
// source) names this card's configured resident AND that resident is loaded.
// Such a grant runs ON the resident — nothing loads and nothing stops, so the
// VRAM floor (INV-arbiter-6's load gate) and the flip do not apply. An
// unnamed demand is borrower admission and takes the full cold-swap/flip path
// unchanged (the retired -borrowers vs -reservations split); a demand naming another runtime is a peer swap and never adopts
// (a runtime its slot swaps in itself reads as the lane's resident: laneUnit).
// A demand naming the lane peer the card has LOADED runs on that peer the
// same way (2026-11-17, R1-d): the host-lock spare passes it as work on the
// loaded runtime, and the flip would stop the very runtime it asks for
// (11-13 17:01-17:15: beside an excluded runtime's lock the card-1 was then left empty).
func (a *Arbiter) adoptsResident(card string, req Request) bool {
	unit := a.laneUnit(card, req.Unit)
	if unit == "" {
		return false
	}
	c, ok := a.reg.Card(card)
	if !ok || c.ResidentModelKey() == "" || unit != c.ResidentModelKey() {
		return false
	}
	if loaded := a.loadedRuntimeKey(card); loaded != "" && loaded != c.ResidentModelKey() && loaded != req.Unit {
		return false // another peer is loaded: that is the swap-to-resident flip, not a warm adopt
	}
	return a.residentActive(card)
}

// flipStopRetry is the instructed retry after the flip's stop decision ships
// (the old acquire's "gpu leased; short TTL, retry" cadence, scaled to the
// teardown of one resident).
const flipStopRetry = 5 * time.Second

// flipHoldRemaining reports the flip-hold window still open on a card
// (INV-arbiter-5: a flip is refused until anchorTS+holdSecs — the instructed
// busy the refusal table promises).
// flipWarrants reports whether a grant may legitimately STOP the card's
// managed resident (the 2026-10-30 resident-flip gate fix). The flip exists
// to hand the card to a DIFFERENT serveable runtime (a swappable peer) or to
// a unit-less legacy borrower (persona_a's flip frees the card — the operator's
// law). It must NEVER fire:
//   - for the resident's own unit (the resident IS the demand — after a park
//     lapse the resident's own next job SIGTERMed the exact model it wanted);
//   - for a runtime the card cannot serve (a card-b-q4 request walking onto the
//     card-1 stopped the live q6 resident and then granted NOTHING — live
//     generations died every 2-4 minutes and the reload OOMed).
//
// Serve-set membership is config.Card.Serves — the ONE definition shared with
// the actor's RuntimeSet gate and the queue's named-model hold.
func (a *Arbiter) flipWarrants(card string, req Request, onWinner *holder) bool {
	// THE CARD LOCK'S BELT (the card-lock design note point 6 / R4b): while a
	// lock stands, a request that is not for the locked unit never flips — the
	// external idle-flip path must not stop a model the operator pinned. This
	// runs BEFORE the unit-less early-return below so a unit-less borrower
	// (req.Unit == "", never equal to a non-empty lock.unit) is barred too; the
	// grant() gate is the buckle, this is the belt for the idle-flip path.
	//
	// A deliberate consequence: a unit-less request on the locked unit that
	// passes the grant gate below the VRAM floor now answers insufficient_vram
	// instead of granting via a flip — the lock intentionally removes the
	// unitless flip fallback (a unit-less borrower never loads or switches on a
	// locked card). That is the safe residual: the borrower never switches the
	// locked model, it simply cannot be handed the card by a flip while the lock
	// stands.
	if lock, ok := a.cardLocked(card); ok && req.Unit != lock.unit {
		return false
	}
	if req.Unit == "" {
		return true // unit-less legacy borrowers keep the flip (persona_a's law)
	}
	unit := a.laneUnit(card, req.Unit)
	c, ok := a.reg.Card(card)
	if !ok {
		return false
	}
	// The unit the flip would STOP: the winner's recorded role (a swapped-in
	// peer holding the card), else the runtime the plane reports loaded (a
	// peer left behind with no row — 2026-11-04: `card-a-q6` sat on the card-1
	// for 10 minutes answering every claim insufficient_vram, PLAN.md F8),
	// else the configured resident.
	stopUnit := c.ResidentModelKey()
	if loaded := a.loadedRuntimeKey(card); loaded != "" {
		stopUnit = loaded
	}
	if onWinner != nil && onWinner.role != "" {
		stopUnit = a.laneUnit(card, onWinner.role)
	}
	if unit == stopUnit {
		return false // the demand IS the loaded unit — never stop it for itself
	}
	// The card may take the request only if it can run it: its configured
	// resident (the swap-TO-resident flip) or a swappable peer (the
	// swap-to-peer flip). Anything else never flips.
	return unit == c.ResidentModelKey() || c.Serves(unit)
}

// laneUnit is the unit the card's own turn-taking (the warm adopt, the flip,
// the flip hold's resident demand, the cool-off's hot model) reads for a
// managed demand naming unit. A runtime that needs no lease of its own is
// swapped in by its slot under the lane's grant (INV-execution-8), so for the
// card it is the lane's resident; the resident and a host-RAM-excluded peer
// read themselves. The demand's own unit stays what it is everywhere else: the
// row's role, the claim's unit and the host-lock spare read the runtime the
// job loads (CO-18c, 2026-11-13: a `card-a-q6` job that named the lane's
// `card-a-q5` was spared beside an excluded runtime and its swap emptied the card-1).
func (a *Arbiter) laneUnit(card, unit string) string {
	if unit == "" || a.isExcluded(unit) {
		return unit
	}
	if c, ok := a.reg.Card(card); ok && c.ResidentModelKey() != "" {
		return c.ResidentModelKey()
	}
	return unit
}

func (a *Arbiter) flipHoldRemaining(card string, now time.Time) time.Duration {
	t := a.flips[card]
	if t == nil || t.holdSecs <= 0 {
		return 0
	}
	if rem := t.anchorTS.Add(time.Duration(t.holdSecs) * time.Second).Sub(now); rem > 0 {
		return rem
	}
	return 0
}

// armResident records that the card's resident runtime started under the
// arbiter's own grant family (grant-gated starts: the resident cannot load
// without one). The flip engages only against an ARMED resident — an
// unmanaged VRAM hog is never "flipped", it is fenced (INV-arbiter-6).
func (a *Arbiter) armResident(card string) {
	if a.resident == nil {
		a.resident = map[string]bool{}
	}
	a.resident[card] = true
}

// disarmResident records the flip's stop: the resident is on its way out and
// no second stop is formed for it.
func (a *Arbiter) disarmResident(card string) {
	if a.resident != nil {
		a.resident[card] = false
	}
}

// residentArmed reports whether the card's resident is loaded (or armed to
// load) under a grant family.
func (a *Arbiter) residentArmed(card string) bool {
	return a.resident[card]
}

// SetResidencyReporter wires the runtime plane's reported residency. With
// it, residentActive is the retired arbiter's `_unit_active(resident_unit)`
// gate: the flip engages against the card's CONFIGURED resident whenever it
// is loaded, however it was started (the retired arbiter stopped its
// configured unit regardless of who launched it).
func (a *Arbiter) SetResidencyReporter(fn func(card string) bool) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	a.residency = fn
}

// SetLoadedRuntimeReporter wires the runtime plane's report of WHICH managed
// runtime a card has loaded (its model key, "" = nothing managed). The flip
// stops that runtime, resident or swappable peer, when no lease row names
// it (PLAN.md F8). nil keeps the configured-resident assumption.
func (a *Arbiter) SetLoadedRuntimeReporter(fn func(card string) string) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	a.loadedRuntime = fn
}

func (a *Arbiter) loadedRuntimeKey(card string) string {
	if a.loadedRuntime == nil {
		return ""
	}
	return a.loadedRuntime(card)
}

// residentActive reports whether the card's managed resident is loaded:
// armed under the arbiter's grants, or positively reported by the runtime
// plane. Below-floor VRAM with the managed resident loaded is the flip's
// case; with it unloaded, the blocker is an unmanaged squatter (fenced,
// INV-arbiter-6).
func (a *Arbiter) residentActive(card string) bool {
	if a.resident[card] {
		return true
	}
	return a.residency != nil && a.residency(card)
}

// ResidentBusyProof is the cold gate's residency busy-proof (G4, 2026-10-30:
// "card not proven busy" while the resident was idle — the proof read a live
// lease id ONLY, so a card occupied by its loaded resident read unproven and
// cold_start_denied hot-looped). A card whose managed resident is loaded is
// OCCUPIED — in the original the resident's own queue-ownership lease WAS
// that proof (reap: "Expiring queue ownership does not unload healthy idle residency"). The proof is the resident's own model key
// (opaque identity, INV-config-5); "" = no residency evidence, never a guess.
func (a *Arbiter) ResidentBusyProof(card string) string {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	if !a.residentActive(card) {
		return ""
	}
	if c, ok := a.reg.Card(card); ok {
		if k := c.ResidentModelKey(); k != "" {
			return "resident:" + k
		}
	}
	return "resident"
}

// markPendingFlip records the flip in flight: the stop shipped for req's job
// and that job's next grant over a clean card is the flip's grant — it carries
// stopped_units so the release restores the resident. The flip is the job's,
// not its owner's (CO-18b): a slot asks for each of its queued jobs under one
// lease, and on 2026-11-13 its next job took a flip made for another and got
// the stop of its own runtime. It ARMS the flip-hold
// (INV-arbiter-5: "after a flip, the opposite flip is barred for the flip-hold
// window"): the anchor is the flip moment and the hold is the card's
// flip_hold_secs — the release-side restore defers behind it and a re-grant
// over the un-restored card inherits it (grant.go's nextFlipHold).
func (a *Arbiter) markPendingFlip(card string, req Request) {
	if a.flips == nil {
		a.flips = map[string]*flipTracker{}
	}
	t := a.flips[card]
	if t == nil {
		t = &flipTracker{}
		a.flips[card] = t
	}
	t.pendingFlip = claimID(req.Owner, req.JobID)
	if req.QueueTurn == QueueOffered {
		t.stopRetryUntil = a.now().Add(flipStopRetry)
	}
	if t.anchorID == "" {
		t.anchorID = req.Owner
		t.anchorTS = a.now()
	}
	if t.holdSecs <= 0 {
		t.holdSecs = a.cardFlipHold(card)
	}
}

// noteRestore records the restore-side flip mark (the original `_mark_flip("to_resident")` at every restore): the window RE-ARMS from the
// restore moment ("either unlock re-arms the window"), so the opposite flip
// is again held for the card's flip_hold_secs.
func (a *Arbiter) noteRestore(card string) {
	if a.flips == nil {
		a.flips = map[string]*flipTracker{}
	}
	t := a.flips[card]
	if t == nil {
		t = &flipTracker{}
		a.flips[card] = t
	}
	t.anchorID = "restore"
	t.anchorTS = a.now()
	t.holdSecs = a.cardFlipHold(card)
}

// takePendingFlip consumes the card's pending flip when the requesting job is
// the one whose stop shipped (any other grant, another job of the same owner
// included, is an ordinary grant — the flip family belongs to its job).
func (a *Arbiter) takePendingFlip(card string, req Request) bool {
	t := a.flips[card]
	if t == nil || t.pendingFlip == "" {
		return false
	}
	matched := t.pendingFlip == claimID(req.Owner, req.JobID)
	t.pendingFlip = "" // any grant ends the pending state
	t.stopRetryUntil = time.Time{}
	return matched
}

// LegacyLease reports the live lease on a card for the retired dialect's
// status read (side-effect-free, like OpenLeases): the handle, the seconds
// left, the lease priority and the row's RECORDED role — the holder's honest
// identity for the response echo (the old surface's client/held_by fields
// must name the REAL holder, never the requester's self-name; 2026-10-30: an
// echo of the requester's own client name made a foreign card-b-q4 holder read
// as "persona_a" and misled the caller's conservative stale-lease check).
// ok is false when no live lease covers the card.
func (a *Arbiter) LegacyLease(card string) (id string, remaining time.Duration, priority int, role string, ok bool) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	rows, err := a.store.holdersOnCard(card)
	if err != nil || len(rows) == 0 {
		return "", 0, 0, "", false
	}
	now := a.now()
	checker := a.checkerFor(card)
	for _, r := range rows {
		if r.released {
			continue
		}
		h := holderFromRow(r, card, a.liveness, a.hostram, now)
		if h.holdsNow(checker, now) {
			id = r.ownerID
			remaining = r.expiry.Sub(now)
			priority = r.priority
			role = r.role
			ok = true
			return
		}
		if r.released {
			// A released row is the flip machinery's retained anchor until its
			// hold unlocks and the restore runs — never reap it from a status
			// read (the restore actuation owns its removal).
			continue
		}
		// Provably dead holder: reap it on the status path too (the status
		// poll is the lazy reap's trigger — a waiting worker's poll then
		// clears the card) and never report it as holding. Before this wire
		// the projection reported dead/zombie rows as the card's holder and
		// every waiting worker aborted its fresh lease ("held by another or
		// unproven owner") — the start-and-die starvation of 2026-10-29.
		_ = a.store.delete(r.ownerID)
	}
	return "", 0, 0, "", false
}
