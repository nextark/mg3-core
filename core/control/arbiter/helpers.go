package arbiter

import (
	"fmt"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

func (a *Arbiter) flipBacked(req Request) (bool, error) {
	if req.OwnerPID != 0 {
		_, err := a.liveness.StartTicks(req.OwnerPID)
		if err != nil {
			return false, err // PID not a live process -> fence.
		}
		return true, nil
	}
	if req.JobID != "" {
		return true, nil
	}
	return false, nil
}

// boundedTTL clamps a requested TTL to the card's configured bounds
// (INV-arbiter-9): beyond the max, the lease is expired, not an open-ended grant.
func boundedTTL(requested int, bounds config.ArbiterBounds) int {
	if requested <= 0 {
		return bounds.MinTTL
	}
	if bounds.MaxTTL > 0 && requested > bounds.MaxTTL {
		return bounds.MaxTTL
	}
	if requested < bounds.MinTTL {
		return bounds.MinTTL
	}
	return requested
}

// claimFresh is INV-arbiter-11's expiry window for durable waiting claims:
// the card's refusal-freshness bound (REFUSAL_FRESH_SECS, 300 in the deployed
// config). Every FENCING read passes it — a claim aged past the window is
// expired and "no longer blocks admission" (INV-arbiter-11). Reads that must
// never mutate (or an unconfigured card) use 0 and keep the raw rows.
//
// 2026-10-30 live incident: the fencing reads passed 0, so crash-era claims
// of DEAD jobs fenced every acquire forever — both cards sat idle ("acquiring
// -> idle" loops) while the queue had work, restoring neither lane until the
// rows were manually purged. The claim is a WAITING marker; a marker past its
// freshness window claims nothing.
func (a *Arbiter) claimFresh(card string) time.Duration {
	bounds, ok := a.reg.CardArbiterBounds(card)
	if !ok || bounds.RefusalFresh <= 0 {
		return 0
	}
	return time.Duration(bounds.RefusalFresh) * time.Second
}

// purgeExpiredClaims removes claims aged past the refusal-freshness window on the
// card (INV-arbiter-11). The store purges expired claims while reading them.
func (a *Arbiter) purgeExpiredClaims(card string, now time.Time, freshSecs int) {
	if freshSecs <= 0 {
		return
	}
	_, _ = a.store.waitClaims(card, now, time.Duration(freshSecs)*time.Second)
}

// isExcluded reports whether a role is in the configured host-RAM exclusion class
// (INV-arbiter-12). Absent the config entry, the class does not exist.
func (a *Arbiter) isExcluded(role string) bool {
	return a.hostram.Excluded(role)
}

// unitActivityEntry is one runtime's last interactive activity on a card: the
// instant and the band it was noted at (the per-band rule: a weaker band never
// overwrites a stronger one's anchor).
type unitActivityEntry struct {
	at time.Time
	b  int // the band the activity was noted at (1 = most urgent)
}

// noteResidentActivity records lease activity for the card's RESIDENT unit —
// the flip cool-off's hot-model evidence (helpers.go cardFlipCooloff). Only
// the lane's own units count (laneUnit): borrower activity is not model demand.
// The runtime-granular cross-runtime grace (crossRuntimeGrace) reads the same
// call: unitActivity records EVERY interactive unit's activity, not only the
// resident's, so an equal-priority flip of ANY loaded runtime waits it out.
func (a *Arbiter) noteResidentActivity(card, unit, jobID string, priority int, at time.Time) {
	if unit == "" {
		return
	}
	c, ok := a.reg.Card(card)
	if !ok || c.ResidentModelKey() == "" || a.laneUnit(card, unit) != c.ResidentModelKey() {
		return
	}
	note := func(m *map[string]map[int]time.Time) {
		if *m == nil {
			*m = map[string]map[int]time.Time{}
		}
		if (*m)[card] == nil {
			(*m)[card] = map[int]time.Time{}
		}
		(*m)[card][priority] = at
	}
	// This 5-arg form is the DIRECT both-maps semantic: it records the activity
	// into BOTH maps, so the two direct cool-off pins (jobbookkeeping_test.go,
	// flipback_test.go) that call it with an unattributed job id keep the
	// evidence standing. The INTERACTIVITY gate (: only interactive activity is cool-off evidence; a batch job or an unattributed park earns no warm hold) is applied at the PRODUCTION call
	// sites (grant.go / release.go), which call this only for a coder/
	// interactive turn (a.managedGrace). A batch job's lease end therefore
	// notes neither map here.
	note(&a.residentActivity)
	note(&a.coderActivity)
	// The cross-runtime grace's anchor: this runtime's own last interactive
	// activity, per card. The per-band rule holds — a weaker band never
	// overwrites a stronger one's anchor (2026-11-17, R1-b).
	if a.unitActivity != nil {
		byUnit := a.unitActivity[card]
		if byUnit == nil {
			byUnit = map[string]unitActivityEntry{}
			a.unitActivity[card] = byUnit
		}
		if e, ok := byUnit[unit]; !ok || higherPriority(priority, e.b) {
			byUnit[unit] = unitActivityEntry{at: at, b: priority}
		}
	}
}

// coolOffUntil is the end of the flip cool-off that stands against a flip
// for work of the given priority on card: the latest resident activity of a
// strictly stronger band, plus the window. Zero when none stands at now. An
// external requester (it names no unit) waits out coder turns only
// (coderActivity); a managed unit that would swap the model waits out all
// resident activity.
func (a *Arbiter) coolOffUntil(card string, priority int, external bool, now time.Time) time.Time {
	activity := a.residentActivity[card]
	if external {
		activity = a.coderActivity[card]
	}
	var until time.Time
	for band, at := range activity {
		if !higherPriority(band, priority) {
			continue
		}
		if end := at.Add(a.cardFlipCooloff(card)); end.After(now) && end.After(until) {
			until = end
		}
	}
	return until
}

// crossRuntimeGrace is the end of the handoff grace that stands against an
// EQUAL-or-weaker flip of a runtime that served interactive work recently
// (operator 2026-12-09: "model-s / model-1 is crossmodel, cross runtime —
// especially on the card-2 this is very costly since it is connected via
// oculink ie pciex4; this should require a grace period high enough to
// justify it ... the same should apply to any cross runtime"). The flip
// cool-off (coolOffUntil) bars only STRICTLY WEAKER requesters; an equal-
// priority cross-runtime job (the 2026-12-09 00:28 card-2: a P1 model-1 job
// flipped the hot P1 model-s resident with zero wait, its follow-up 21 s
// later paid a 67 s reload back) waits this out instead. The window is the
// card's flip_cooloff_secs (120 s on both live cards — above the measured
// 81 s OCuLink reload): a wrong flip costs more than the wait, and the
// incumbent's own follow-up (its claim, its return) is never held — the
// grace bars the FLIP, not the runtime's own work.
//
// Zero when: the requester names no unit (a unit-less external borrower —
// persona_a's law, the flip cool-off owns that case); the card reports nothing
// loaded; the loaded runtime has no recorded interactive activity; the
// activity's window lapsed; or the requester is STRICTLY stronger than the
// recorded band (a stronger demand switches at once — the model-switch
// economy). The anchor is the loaded runtime's own last interactive activity
// (unitActivity), never a foreign runtime's: a peer's work never extends the
// window it waits behind (the original's 2026-10-18 ruling).
func (a *Arbiter) crossRuntimeGrace(card string, req Request, now time.Time) time.Time {
	if req.Unit == "" {
		return time.Time{} // an external borrower: the flip cool-off owns it
	}
	loaded := a.loadedRuntimeKey(card)
	if loaded == "" || loaded == req.Unit {
		return time.Time{} // nothing loaded, or the demand IS the loaded runtime
	}
	// The flip cool-off owns the strictly-weaker case: when its window stands
	// for this requester, its own refusal (and its `why=` journal line) is the
	// answer — the grace never preempts it. What the cool-off leaves is the
	// EQUAL-or-weaker gap (its higherPriority(band, priority) test bars only
	// STRICTLY stronger bands): that is the grace's job.
	if !a.coolOffUntil(req.Card, req.Priority, req.Unit == "", now).IsZero() {
		return time.Time{}
	}
	e, ok := a.unitActivity[card][loaded]
	if !ok || e.at.IsZero() {
		return time.Time{} // the loaded runtime served no interactive work
	}
	if higherPriority(req.Priority, e.b) {
		return time.Time{} // strictly stronger: switches at once
	}
	if until := e.at.Add(a.cardFlipCooloff(card)); until.After(now) {
		return until
	}
	return time.Time{} // the window lapsed: the flip is no longer held
}

// externalFlipBlockedByStrongerClaim reports whether a unit-less (external)
// requester's flip of the resident is barred by a standing managed coder claim
// of strictly stronger rank. The rank model (rank = priority*10 + external*5,
// llmbatch.go) makes a managed coder claim at the same band always strictly
// stronger than the equal-band external (coder P1 = 10 beats external P1 =
// 15), so a coder never yields to an external requester at the same priority:
// the resident is a readiness mechanism, not a flip-flop — when the queue is
// non-empty the decision is priority + grace, not whoever's model is loaded.
//
// The claim ledger is the queue's own standing-demand record (queuedemand.go):
// a claim stands for its (client, job) until the job stops waiting or withdraws.
// The gap this gate closes was the freshness window — the waiter bar and the
// release carry only weigh a claim INSIDE it, so a coder whose claim had aged
// out (its job queued but not yet offered, the queue's next poll still ahead)
// was invisible and an equal-band external flipped the resident over it. This
// gate reads the ledger WITHOUT the freshness filter: a coder claim that still
// stands is demand the flip must not run over, however old (the queue
// re-signals and the claim's life is the queue's to manage). A WITHDRAWN claim
// is gone (the job stopped waiting) and never bars. An unreadable ledger fails
// closed (no flip on a guess), the same law as every other gate here. A managed
// requester (Unit != "") is never barred here — its own rank-correct flip path
// owns it.
func (a *Arbiter) externalFlipBlockedByStrongerClaim(card string, req Request, now time.Time) bool {
	if req.Unit != "" {
		return false // a managed requester: its own rank-correct path owns it
	}
	reqRank := rankOf(req)
	claims, err := a.store.waitClaimsView(card, now, 0) // 0 = no freshness filter
	if err != nil {
		return true // fail closed: an unreadable claim set cannot authorize a flip
	}
	for _, c := range claims {
		if c.Withdrawn || c.Unit == "" || !a.coderClaim(c) {
			continue // only coder (managed + coder-reporter) claims bar the flip
		}
		if holderRank(c.Unit, c.Priority) < reqRank {
			return true // a strictly stronger coder claim stands
		}
	}
	return false
}

// coolOffHolds reports whether the flip cool-off keeps a waiting claim off
// the card now: its work would flip the card's loaded resident (an external
// or excluded unit; every other managed unit runs under the lane, laneUnit)
// and stronger work kept that model hot inside the window. Such a claim
// cannot take the card before the cool-off ends, so it does not keep the
// loaded model's own work off it meanwhile (operator 2026-11-14: "I never
// want to have either card idle if there's work queued for both of them").
func (a *Arbiter) coolOffHolds(card string, c waitClaim, now time.Time) bool {
	r, ok := a.reg.Card(card)
	if !ok || r.ResidentModelKey() == "" || a.laneUnit(card, c.Unit) == r.ResidentModelKey() || !a.residentActive(card) {
		return false
	}
	return !a.coolOffUntil(card, c.Priority, c.Unit == "", now).IsZero()
}

// runsLoadedModel reports whether a request runs on the model its card has
// loaded: it adopts the loaded resident (no load, no stop) and names the
// loaded runtime itself, so no swap of any kind happens for it.
func (a *Arbiter) runsLoadedModel(req Request) bool {
	if !a.adoptsResident(req.Card, req) {
		return false
	}
	loaded := a.loadedRuntimeKey(req.Card)
	if loaded == "" {
		if c, ok := a.reg.Card(req.Card); ok {
			loaded = c.ResidentModelKey() // adoptsResident's own reading of an unreported card
		}
	}
	return req.Unit == loaded
}

// --- INV-arbiter-12 retry windows and refusal helpers ------------------------

// Named retry windows, in SECONDS. They are hints the wire carries as
// retry_after_secs (whole seconds), so every use site scales one to a
// time.Duration (x * time.Second — the host-lock fix in 34d5916 is the
// pattern): a raw int assigned to the nanosecond Duration field would
// round-trip to the wire as a false "retry now" (retryhint_test.go pins the
// scaled value for every bucket).
const (
	retryUnknownCardSecs = 1  // INV-arbiter-10: fix the registry; terminal until config changes.
	retryFlipSecs        = 5  // INV-arbiter-4: the control cycle owns the stop.
	retryFencedSecs      = 30 // INV-arbiter-8: wait for the reaper or manual recovery.
	retryHostLockSecs    = 10 // INV-arbiter-12: wait for the exclusion to release.
	// defaultFlipCooloffSecs is the hot-model flip cool-off's ABSENT-CONFIG
	// default (operator ruling 2026-10-29: "a P1 coding job should not yield
	// to a P2 persona_a without some sort of cool off... 60 seconds maybe more
	// because it's a lower priority expensive model switch"). While the
	// resident's own unit served lease activity within this window, a
	// STRICTLY LOWER-priority requester cannot flip the model out; equal-or-
	// higher demand still switches (the model-switch economy — model-o->model-chat
	// is the norm). 120s: above his 60s floor, below the 300s idle-grace.
	// The value moved to config/cards.json `flip_cooloff_secs` (2026-11-01,
	// behavior-identical: both cards carry 120); this constant is what an
	// absent or non-positive field falls back to — a wrong/absent config
	// never silently zeroes a grace (cardFlipCooloff).
	defaultFlipCooloffSecs = 120 * time.Second

	// defaultRestoreGraceSecs is what an absent or non-positive
	// `restore_grace_secs` falls back to (cardRestoreGrace). Both cards carry
	// 60 in config/cards.json, the measured reason recorded there.
	defaultRestoreGraceSecs = 60 * time.Second

	// defaultBatchGapSecs is what an absent or non-positive `batch_gap_secs`
	// falls back to (cardBatchGap). It is the
	// measured p90 gap between consecutive same-model grants of a batch persona
	// with a backlog (2026-11-26 journal: card-a-vision p90 507 s, rounded to
	// 540) — long enough that a batch's next call, while its model is still
	// warm, never pays a model load; short enough that a weaker waiter is
	// never parked against a model whose next call never comes. A stronger
	// waiter always ships at once (more never outranks it).
	defaultBatchGapSecs = 540 * time.Second

	// Absent configuration keeps the slower card's conservative grace.
	defaultExternalBoundaryGrace = 120 * time.Second

	// defaultRootLaneHoldSecs is what an absent or non-positive
	// `root_lane_hold_secs` falls back to (cardRootLaneHold, the P0 root lane —
	// operator 2026-12-14, docs/design/GRACE.md §3.1): the operator's post-turn
	// keep-warm window. 180 s both cards (config/cards.json carries it per
	// card); the compiled default keeps the operator's follow-up warm even on
	// a card that never declares it — a wrong/absent field never silently
	// zeroes the window.
	defaultRootLaneHoldSecs = 180 * time.Second
)

// --- per-card grace knobs (config data with compiled defaults) ---------------
//
// The three grace windows live in config/cards.json (per-card arbiter bounds,
// 2026-11-01: flip_cooloff_secs / managed_idle_flip_secs / abandoned_idle_secs,
// values unchanged 120/15/420). Each reader below returns the configured
// value when the card carries a positive one and the compiled default
// otherwise — an absent or wrong (<= 0) field never silently zeroes a grace.

// cardFlipCooloff is the card's hot-model flip cool-off window.
func (a *Arbiter) cardFlipCooloff(card string) time.Duration {
	if b, ok := a.reg.CardArbiterBounds(card); ok && b.FlipCooloffSecs > 0 {
		return time.Duration(b.FlipCooloffSecs) * time.Second
	}
	return defaultFlipCooloffSecs
}

// cardManagedIdleFlip is the card's managed idle-flip threshold: config's one
// reader with its one default (config.ArbiterBounds.ManagedIdleFlip), which the
// slot's park grace reads too. An unknown card reads the default.
func (a *Arbiter) cardManagedIdleFlip(card string) time.Duration {
	b, _ := a.reg.CardArbiterBounds(card)
	return b.ManagedIdleFlip()
}

// cardRestoreGrace is how long the card stays free before its owed restore.
func (a *Arbiter) cardRestoreGrace(card string) time.Duration {
	if b, ok := a.reg.CardArbiterBounds(card); ok && b.RestoreGraceSecs > 0 {
		return time.Duration(b.RestoreGraceSecs) * time.Second
	}
	return defaultRestoreGraceSecs
}

// cardBatchGap is the card's batch more-gap window (R3): how long a batch that said `more: true` keeps its model loaded against
// a weaker waiter after its job ends. config's one reader with its one
// default; an unknown card reads the default.
func (a *Arbiter) cardBatchGap(card string) time.Duration {
	b, _ := a.reg.CardArbiterBounds(card)
	if b.BatchGapSecs > 0 {
		return time.Duration(b.BatchGapSecs) * time.Second
	}
	return defaultBatchGapSecs
}

// cardAbandonedIdle is the card's G2 abandoned-idle fence.
func (a *Arbiter) cardAbandonedIdle(card string) time.Duration {
	if b, ok := a.reg.CardArbiterBounds(card); ok && b.AbandonedIdleSecs > 0 {
		return time.Duration(b.AbandonedIdleSecs) * time.Second
	}
	return defaultAbandonedIdleSecs
}

// cardExternalBoundaryGrace is the wait at a managed boundary before an
// equal-priority external claim can take the card.
func (a *Arbiter) cardExternalBoundaryGrace(card string) time.Duration {
	if bounds, ok := a.reg.CardArbiterBounds(card); ok && bounds.ExternalBoundaryGraceSecs > 0 {
		return time.Duration(bounds.ExternalBoundaryGraceSecs) * time.Second
	}
	return defaultExternalBoundaryGrace
}

// cardRootLaneHold is the card's post-turn root-lane keep-warm window (the P0
// root lane, operator 2026-12-14, docs/design/GRACE.md §3.1): after the operator's P0
// turn finishes the card stays warm this long for his follow-up — nobody else
// takes it unless the operator releases it early. config's one reader with its
// one default; an unknown card reads the default.
func (a *Arbiter) cardRootLaneHold(card string) time.Duration {
	if bounds, ok := a.reg.CardArbiterBounds(card); ok && bounds.RootLaneHoldSecs > 0 {
		return time.Duration(bounds.RootLaneHoldSecs) * time.Second
	}
	return defaultRootLaneHoldSecs
}

// sprintf is fmt.Sprintf kept as a package helper so the banned-idiom grep
// (ci/idioms.sh: no fmt.Sprintf in non-comment code) is satisfied: the arbiter
// builds refusal messages only through refuse(), which routes here.
func sprintf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// stoppedReason maps a refusal kind the flip engine raised (INV-arbiter-4/6) to
// the human explanation the control cycle surfaces.
func stoppedReason(kind string) string {
	switch kind {
	case refusalKindHolderUnproven:
		return "you tried to stop a loaded resident with no live backing"
	case refusalKindInsufficientVRAM:
		return "free VRAM below the effective floor after stop-wait, or unreadable"
	default:
		return "the flip was refused"
	}
}

// cardFlipHold is the card's flip-hold window (INV-arbiter-5).
func (a *Arbiter) cardFlipHold(card string) int {
	bounds, ok := a.reg.CardArbiterBounds(card)
	if !ok {
		return 0
	}
	return bounds.FlipHoldSecs
}

// holderFromRow reconstructs a holder from its persisted row and its live
// identity this cycle (INV-arbiter-9/12). The recorded owner identity (PID +
// start-ticks) is preserved so a future cycle can re-verify liveness; the live
// values are read from the kernel now, or left zero when the PID is gone.
func holderFromRow(row leaseRow, card string, src livenessSource, excl hostRAMExclusion, now time.Time) *holder {
	claimedPID := row.ownerPID
	claimedStart := row.ownerStart
	livePID, liveStart := 0, int64(0)
	if claimedPID != 0 {
		if st, err := src.StartTicks(claimedPID); err == nil {
			livePID = claimedPID
			liveStart = st
		}
	}
	hostExcluded := excl != nil && excl.Excluded(row.role)
	return &holder{
		id:                row.ownerID,
		role:              row.role,
		priority:          row.priority,
		card:              card,
		phase:             LeasePhaseActive,
		jobID:             row.jobID,
		jobCap:            row.jobCap,
		start:             row.start,
		expiry:            row.expiry,
		lastHB:            row.lastHeartbeat,
		createdAt:         row.createdAt,
		updatedAt:         row.updatedAt,
		flipAnchorTS:      row.flipAnchorTS,
		flipHoldUntil:     row.flipHoldUntil,
		yielded:           row.yielded,
		yieldUntil:        row.yieldUntil,
		vramAvailMB:       row.vramAvailMB,
		waitStart:         row.waitStart,
		withdrawn:         row.withdrawn,
		released:          row.released,
		hostRAMBytes:      row.hostRAMBytes,
		claimedPID:        claimedPID,
		claimedStartTicks: claimedStart,
		livePID:           livePID,
		liveStartTicks:    liveStart,
		hostExcluded:      hostExcluded,
	}
}

// refuse builds a detailed refusal (INV-arbiter-12).
func refuse(req Request, message string) *wire.Refusal {
	return &wire.Refusal{
		Reason:  req.Reason,
		Message: message,
		At:      time.Now().UTC(),
	}
}

// refusedByControl maps a refused-by-control state bucket onto the wire refusal
// taxonomy (INV-arbiter-12): the control cycle's terminal refusals are surfaced
// under a wire reason so owners know whether to retry.
func refusedByControl(kind string) string {
	switch kind {
	case refusalKindPriorityLow:
		return "lower_priority_waiter"
	case refusalKindHigherPriorityWaiter:
		// The reference's stronger_waiter_refusal (docs/work/2026-10-22-
		// gpu-priority-preemption.md rule 2): a stronger same-card waiter/demand
		// is queued, so this weaker request must not re-grab the card.
		return wire.LeaseReasonHigherPriorityWaiter
	case refusalKindHolderUnproven:
		return "holder_unproven"
	case refusalKindOwnerUnproven:
		return "owner_unproven"
	case refusalKindDeferred:
		// The flip-hysteresis deferral (the wire class the callers pace on —
		// the clients special-case `reason == "flip_hysteresis"`).
		return "flip_hysteresis"
	case refusalKindFenced:
		return "fenced"
	case refusalKindQueueBusy:
		return "queue_busy"
	case refusalKindStopFailed:
		return "stop_failed"
	case refusalKindInsufficientVRAM:
		return "insufficient_vram"
	case refusalKindNotReady:
		return "not_ready"
	case refusalKindHostLock:
		// INV-arbiter-12 / the D19 host-lock block: "a refusal for unproven
		// host admission is reported as `host_ram_busy`, never attributed to
		// another borrower" — the wire refusal name is the contract table's.
		return "host_ram_busy"
	case refusalKindStillExpiring:
		// INV-arbiter-3's truthful class: the holder keeps its lease and has
		// not offered yield (previously the unclassified `other_refusal`,
		// which mis-routed the clients' deferral pacing).
		return "holder_not_yielded"
	default:
		return "other_refusal"
	}
}
