package arbiter

import (
	"strconv"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// QueueTurn is in-process authority for lease requests tied to queue rows.
type QueueTurn uint8

const (
	QueueWaiting QueueTurn = iota + 1
	QueueOffered
)

// Request is one owner's request against one card (INV-arbiter-1..12). Card is
// the exact card id the registry governs; the arbiter never aliases it. Owner is
// the durable lease id; priority and job identify who is asking and why.
type Request struct {
	// Card is the exact governed card id (INV-arbiter-10: no aliasing). An
	// empty Card on Renew/Release means the lease identity addresses the lease
	// (shared/spec/lease.json's RenewRequest/ReleaseRequest govern no card
	// key): the arbiter resolves the card from the owner's own recorded row,
	// and a request with no row is the named "nothing is held" refusal. Acquire
	// and RecordDemand always require it.
	Card string `json:"card"`
	// Owner is the durable lease id for this owner on this card.
	Owner string `json:"owner"`
	// Unit is the resident unit this request names (the registered model key
	// the request demands) — the queue-published unit of the typed demand rows
	// (queue.DemandRow.Unit, the single classification owner's rule:
	// core/control/queue/demand.go's demandUnit). It is the ONLY
	// request-side input to the host-RAM exclusion class (INV-arbiter-12) AND
	// the value the lease row records as its own unit (the row-side
	// classification source — "the lease's own recorded unit"): the class is a
	// config fact about a registered model key, and a request that names no
	// unit is never exclusion-classed (the wire acquire body governs no unit
	// key).
	Unit string `json:"unit"`
	// Priority is the job's ADMITTED priority carried unchanged (INV-queue-4);
	// lower is more urgent (P1 beats P2). Admission clamps 1-5 (INV-queue-3)
	// and the lease boundary validates that value: it is never re-clamped,
	// defaulted or re-ranked at the lease. Acquire and RecordDemand reject an
	// out-of-range value (a recorded priority the admission never admitted is
	// authority nobody authorized); renew reads the lease's RECORDED priority
	// instead of any renew-time claim.
	Priority int `json:"priority"`
	// JobID is the in-flight job this lease backs, if any.
	JobID     string    `json:"active_job_id"`
	QueueTurn QueueTurn `json:"-"`
	// CodingHandoffHeld is the queue's live P1 or tool-follow-up protection
	// for an external borrower. It is never accepted from a lease body.
	CodingHandoffHeld bool `json:"-"`
	// JobCap is the capability the job requires (a config-derived value, never a
	// model name or card number — INV-config-5).
	JobCap string `json:"job_cap"`
	// TTLSeconds is the requested lease TTL (INV-arbiter-9).
	TTLSeconds int `json:"ttl_secs"`
	// MinVRAMMB is the request's minimum free VRAM, over the card floor
	// (INV-arbiter-6).
	MinVRAMMB int `json:"min_vram_mb"`
	// OwnerPID is the live owner process for a flip (INV-arbiter-4) and the
	// claimed owner identity of a grant (INV-arbiter-1: liveness is PID +
	// start-ticks plus an explicit phase). Zero or absent means no live
	// backing; a grant claims its owner here and the arbiter records the
	// kernel's start-ticks alongside it, or refuses owner_unproven — a lease
	// granted with an unproven identity is dead on its next cycle and holds
	// authority nobody can hold.
	OwnerPID int `json:"owner_pid"`
	// LeasePhase is the explicit lease phase a renewal claims (INV-arbiter-1).
	// The wire's RenewRequest carries it; an empty value means the caller
	// claimed no phase (in-process callers that rely on the row's recorded
	// phase). A renewal claiming a phase other than the active one does not
	// assert a live lease.
	LeasePhase string `json:"lease_phase"`
	// Reason is the human explanation, surfaced on refusal.
	Reason string `json:"reason"`
	// HostRAMBytes is an UNNAMED borrower's declared peak host-RAM need in
	// bytes (the acquire body's host_ram_bytes, INV-arbiter-13). 0 is
	// undeclared: the borrower keeps INV-arbiter-12's blanket exclusion. A
	// request naming a Unit is declared by its model's config instead.
	HostRAMBytes int64 `json:"host_ram_bytes"`
	// Batch carries the caller's batch hint (docs/BATCH_RELEASE_PLAN.md R3): the
	// `{"id": "<string>", "more": true}` object the request body sends. ID is an
	// opaque batch identity (display/log only, never keyed on). More is the
	// hint: a BATCH request that still has more calls for the same model coming
	// keeps its model for at most the card's batch_gap_secs — it never outranks
	// a stronger waiter. Absent or More=false means R2 applies at the job
	// boundary: the card goes to the best waiter at once. The R1 classification
	// (interactive vs batch) is derived at the gateway/admission from the native
	// session, the job's SessionID and the configured interactive_personas, and
	// is what gates the flip cool-off's hot-model evidence (R2: batch activity
	// earns no warm hold).
	Batch BatchHint `json:"batch,omitempty"`

	// admittedRAM is the host RAM the ledger admitted this request against
	// (its need plus the growth reserved for every other holder), set by the
	// host-RAM decision for the grant record it rides (INV-arbiter-13). Never
	// a wire field.
	admittedRAM int64
	// fitLine is the admission's fit line (AA-6, CORE_REQUESTS 2026-11-26):
	// the ledger's figures a granted host-RAM admission weighed, carried on the
	// admit path and appended to the granted claim line so a grant is as
	// readable as a refusal. "" when the admission weighed no fit or refused.
	// Never a wire field.
	fitLine string
}

// BatchHint is the request body's `batch` object (docs/BATCH_RELEASE_PLAN.md
// R3): the caller's hint that more of its calls for the same model are coming.
// ID is an opaque batch identity (display/log only, never keyed on); More is
// the hint itself. A batch request that says more: true keeps its model loaded
// for at most the card's batch_gap_secs against a WEAKER waiter after its job
// ends (its next call, while the model is still warm, never pays a model
// load); a stronger waiter always ships at once — the hint is never a rank.
// Absent (or More false) the R2 rule applies at the job boundary: the card
// goes to the best waiter at once.
type BatchHint struct {
	ID   string `json:"id,omitempty"`
	More bool   `json:"more,omitempty"`
}

// moreHint reports whether the request carries the batch hint's more: true.
func (r Request) moreHint() bool { return r.Batch.More }

// Result is the arbiter's decision on a Request (INV-arbiter-1..12).
type Result struct {
	// State is the decision bucket: "granted", "released", "renewed",
	// "yielded", "recorded" (the demand-only entry point) or a named refusal
	// bucket. Callers act on the state, never a flag. The WIRE form of a
	// refusal carries shared/spec/lease.json's RefusalState vocabulary — the
	// mapping is applied at the wire boundary (refusalstate.go).
	State string `json:"state"`

	// Restore reports how a released lease's resident is restored (INV-arbiter-5):
	// "immediate" when the holder was provably dead, or "deferred" when the
	// flip-hold window is open. Empty unless State == "released".
	Restore string `json:"restore,omitempty"`

	// LeaseID is the granted or renewed lease id.
	LeaseID string `json:"lease_id"`
	// TTLSeconds is the granted lease TTL, after TTL bounds (INV-arbiter-9).
	TTLSeconds int `json:"ttl_secs"`

	// StoppedUnits lists resident units the arbiter stopped for a grant.
	StoppedUnits []string `json:"stopped_units"`
	// Yielded reports whether a holder cooperatively yielded (INV-arbiter-3).
	Yielded bool `json:"yield"`
	// YieldPriority is the yielding holder's priority.
	YieldPriority int `json:"yield_priority"`
	// YieldReason names why the holder yielded.
	YieldReason string `json:"yield_reason"`
	// DemandWaitSecs is the wait age of a fresh same-card demand, if any
	// (INV-arbiter-3).
	DemandWaitSecs int `json:"demand_wait_secs"`

	// RetryAfter is a positive hint for a transient refusal (INV-arbiter-11).
	// The cooperative-yield outcome carries the configured refusal-freshness
	// window here (the refusal table's "refresh by the retry hint"); absent the
	// config bound it is the honest zero.
	RetryAfter time.Duration `json:"retry_after_secs"`

	// Grant is the arbiter's runtime decision record (the D15 runtime.grant
	// event's source — "the grant is the arbiter's decision record"): the same
	// decision as State in the form the decision transport rides (the
	// listener's outbox sends it; the execution plane's start transactions
	// consume it). It is set on a grant (start / switch — the flip's stop+start
	// is one grant family) and on a lease-ending release (stop). Recording
	// demand NEVER sets it (the demand-only entry point has no grant path,
	// INV-arbiter-11/12): a recorded demand is not a grant. It is Go-side
	// decision data, not a lease-API response key (shared/spec/lease.json
	// governs those closed shapes): the record's wire form is the runtime.grant
	// event itself.
	Grant *wire.RuntimeGrant `json:"-"`

	// Refusal is the detailed refusal (INV-arbiter-12). Nil when refused with no
	// extra detail.
	Refusal *wire.Refusal `json:"refusal"`

	// Rule is the decision's named rule (docs/BATCH_RELEASE_PLAN.md item 6):
	// the token the journal carries so nobody has to infer afterwards why a
	// card waited or a grant landed — one of release=batch_done (a batch
	// leaver's release: no warm hold, the card goes to the best waiter at
	// once), release=batch_gap (a more: true batch just ended: the model
	// stays loaded for at most the card's batch_gap_secs against a weaker
	// waiter), release=interactive_hold (an interactive turn's warm holds —
	// the flip-hold defer, the idle-flip window — stand: the model's next
	// request is expected) or release=cooloff (the flip cool-off: the
	// resident's model is hot against a weaker flip). Empty when the
	// decision is governed by no release rule (a free card, a VRAM fence,
	// the host lock — the line's existing why= fact stands). Journal data
	// only (the managed_claim / external_claim lines' rule= field), never a
	// wire field.
	Rule string `json:"-"`
}

// Acquire handles one owner's request on one card. It runs the full decision
// engine (INV-arbiter-1..12) and persists the affected rows.
//
// It is the exported decision entry point: the control-plane lease API and the
// tests/contracts/arbiter suite drive the engine through this public surface. It
// returns a Result. A nil result would mean the request could not be evaluated;
// the engine instead returns the named refusal bucket (e.g. no_card for an
// unknown card).
func (a *Arbiter) Acquire(req Request) Result {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	if req.JobID != "" {
		// G2's activity source: a renewal/acquire naming its backed job
		// (LeaseRenew.active_job_id — the slot actor's activity clock). The
		// CLASS gate lives in noteWorkActivity: an external unit-less holder
		// (persona_a) is never activity-backed by job claims — its activity is
		// the GPU actually working ("no grace period for persona_a", 2026-10-31).
		a.noteWorkActivity(req.Owner)
	}

	res := a.acquireInner(req)
	// The owed resident restore (the original's recorded deferred restore —
	// restore.py `_defer_restore` + the reaper) rides the next grantless
	// result while its card is free of live holders: the restore record goes
	// to the execution plane through the same decision channel (forwardDecision),
	// so the resident returns at the no-flap moment instead of at the next
	// job's cold-start (the 2026-10-29 "model keeps going away" churn).
	if res.Grant == nil {
		if g := a.takePendingRestore(); g != nil {
			res.Grant = g
		}
	}
	return res
}

// decisionWhy is the why= of a decision's journal line, managed_claim and
// external_claim alike: the host-lock fact that refused it, else a refusal's
// own message quoted (the flip hold and the cool-off answer the bare state
// "busy": until 2026-11-17 their lines said why=-), else none.
func decisionWhy(refusedWhy string, res Result) string {
	if refusedWhy == "" && res.State != "granted" && res.Refusal != nil {
		return strconv.Quote(res.Refusal.Message)
	}
	return refusedWhy
}

func (a *Arbiter) acquireInner(req Request) (res Result) {
	// INV-queue-4: the lease carries the admitted priority unchanged. The
	// boundary validates that value (1-5, admission's clamp) and never
	// re-decides it — an out-of-range priority is rejected here, never
	// clamped, defaulted or re-ranked (a repair would mint authority the
	// admission never admitted).
	if err := wire.ValidateLeasePriority(req.Priority); err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, err.Error())}
	}
	bounds, ok := a.reg.CardArbiterBounds(req.Card)
	if !ok {
		// INV-arbiter-7/10: an unknown card fences — it never guesses.
		return Result{State: refusalKindNoCard, RetryAfter: retryUnknownCardSecs * time.Second}
	}

	now := a.now()
	checker := a.checkerFor(req.Card)
	ls := newLeaseState(req.Card, now, checker)

	// INV-arbiter-1: enumerate every persisted holder on this card and verify
	// each one's live identity (PID + start-ticks) before using it.
	rows, err := a.store.holdersOnCard(req.Card)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store read failed: %v", err))}
	}
	for _, row := range rows {
		h := holderFromRow(row, req.Card, a.liveness, a.hostram, now)
		// retained is the row-lifetime rule (types.go): present on the card —
		// a live lease for an active row, the restore-debt anchor / resume
		// evidence for a released one — and a reap candidate otherwise.
		// G2 (2026-10-31): a holder whose abandoned-idle rule fires does NOT
		// hold now — it is a dead candidate and the reap decides its fate.
		// Without this consult a heartbeat-fresh external holder (persona_a's
		// window hold) never reached the idle test and reserved the card
		// forever while the GPU sat dark. The classification itself is not
		// logged: it repeats state on every acquire (CO-12, 2026-11-12: 47 %
		// of mg3-control's journal bytes); the decision it leads to is one
		// `lease_event` line (PLAN.md I5).
		aband := a.abandonedIdleFor(h, now)
		if h.retained(checker, now) && !aband {
			ls.add(h)
			continue
		}
		// INV-arbiter-8: a holder whose recorded identity is unproven this cycle
		// is dead until reaped — record it so the reap decides its fate.
		ls.markDead(h.id, h)
	}
	// INV-arbiter-8: reap provably dead holders once the card's VRAM is
	// observable; otherwise the lease becomes a fence (INV-arbiter-7/8).
	a.reapDead(ls, checker, bounds)

	// INV-arbiter-9: reconstruct the requester's own prior row and recompute its
	// live identity this cycle.
	row, existed, err := a.store.ownerState(req.Owner)
	if err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("store read failed: %v", err))}
	}
	var candidate *holder
	if existed {
		candidate = holderFromRow(row, req.Card, a.liveness, a.hostram, now)
	}

	winnerID, hasWinner := ls.winner()
	var onWinner *holder
	if hasWinner {
		onWinner, _ = ls.get(winnerID)
	}
	// Every decision a requester gets from here on, the host-lock and fence
	// refusals included, reaches its journal note: one line per change of
	// outcome, never one per poll (CO-12). A managed requester's refusal names
	// its reason too (CO-66: on 2026-11-12 "host lock" had to be inferred).
	refusedWhy, sparedBy := "", ""
	if req.Unit == "" {
		defer func() { a.noteExternal(req, res.State, decisionWhy(refusedWhy, res), res.Rule, onWinner, now) }()
	} else {
		defer func() {
			a.noteManaged(req, res.State, decisionWhy(refusedWhy, res), res.Rule, onWinner)
			// The spare is the decision only when the request takes the card:
			// one line per such grant, never one per ask the waiter bar or the
			// flip then refuses (2026-11-13 13:28:12-13:28:54: 26 lines, one
			// grant).
			// AA-6 (CORE_REQUESTS 2026-11-26): a managed grant that took no fit
			// says so on the spare's own line (a grant that never logged a wait
			// logs no managed_claim line, CO-12 — the spare event IS its grant
			// line).
			if sparedBy != "" && res.State == "granted" {
				why := "runtime=" + req.Unit
				if req.fitLine != "" {
					why += " " + req.fitLine
				}
				a.leaseEvent(req.Card, &holder{id: sparedBy}, "host_lock_spared", why, req.Owner, "INV-arbiter-12")
			}
		}()
	}
	if candidate == nil && onWinner != nil {
		// A brand-new owner with no prior row competing against a live holder:
		// carry only its identity and priority so INV-arbiter-2/3 can decide
		// against the incumbent (INV-arbiter-1: no recorded identity yet).
		candidate = &holder{
			id: req.Owner,
			// The row's own recorded unit (INV-arbiter-12's row-side
			// classification source): Request.Unit and nothing else.
			role:         req.Unit,
			priority:     req.Priority,
			hostExcluded: a.isExcluded(req.Unit),
		}
	}

	resuming := candidate != nil && candidate.card == req.Card && candidate.jobID == req.JobID && candidate.holdsNow(checker, now)
	if !resuming {
		if req.CodingHandoffHeld {
			return a.waitForFlip(ls, req, flipStopRetry, "P1 coding turn or tool follow-up holds the card")
		}
		if req.QueueTurn == QueueWaiting {
			return a.waitForFlip(ls, req, a.askAgainHint(req.Card), "queue has not offered this job to this card")
		}
		// THE STANDARD HAND-OFF WAIT (operator 2026-12-14): the card's
		// keep-warm grace runs from when the job FINISHES and is weighed by
		// priority (llmbatch.go releaseGraceHolds). A LOWER band and an equal
		// external (persona_a) claim wait the window out; an equal managed claim
		// (coder or not), a strictly stronger claim and the loaded runtime's own
		// work are the zero-wait exception.
		if a.releaseGraceHolds(req, now) {
			left := a.releasedExternalUntil[req.Card].Sub(now)
			result := a.waitForFlip(ls, req, min(left, a.askAgainHint(req.Card)),
				"keep-warm grace holds after the lease was released")
			result.Rule = "release=external_boundary_grace"
			return result
		}
		// THE P0 ROOT-LANE HOLD (operator 2026-12-14, docs/GRACE.md §3.1): after
		// the operator's P0 turn finishes the card stays warm (default 180 s) for
		// his follow-up — nobody else takes it. Every requester except the
		// operator's own root lane (rank 0) waits the window out; a P0 requester
		// is NEVER held by it (the operator's follow-up takes the card at once).
		// The explicit early-release verb wires ReleaseRootLaneHold (follow-up);
		// until then the hold ends early when the operator's next P0 grant clears
		// it or the window lapses.
		if left := a.rootLaneHoldUntil[req.Card].Sub(now); left > 0 && rankOf(req) != 0 {
			result := a.waitForFlip(ls, req, min(left, a.askAgainHint(req.Card)),
				"root lane hold keeps the card warm for the operator's follow-up")
			result.Rule = "release=root_lane_hold"
			return result
		}
		claim := claimID(req.Owner, req.JobID)
		for card, flip := range a.flips {
			if !now.Before(flip.stopRetryUntil) {
				continue
			}
			if card == req.Card && flip.pendingFlip != claim {
				return a.waitForFlip(ls, req, flip.stopRetryUntil.Sub(now), "another job's queue handoff is stopping the resident")
			}
			if card != req.Card && flip.pendingFlip == claim {
				return a.waitForFlip(ls, req, flip.stopRetryUntil.Sub(now), "this job's queue handoff is on another card")
			}
		}
	}

	// INV-arbiter-8: a dead holder left unreaped (the card's VRAM is
	// unobservable) fences fresh admission — the lease state stays.
	if onWinner == nil && len(ls.dead) > 0 {
		return Result{State: refusalKindFenced, RetryAfter: retryFencedSecs * time.Second, Refusal: refuse(req, "an expired/abandoned lease is unreaped: the card's VRAM is unobservable")}
	}

	// INV-arbiter-5: enforce the flip-hold of any released holder on the card.
	// Once the hold unlocks — provably-dead holder reaped, resident-demand
	// pressure (a fresh same-card waiting claim), or the hold window elapsed —
	// the release-side restore proceeds: the anchor is cleared and the released
	// holder removed so the normal decision runs with no winner (a re-grant over
	// an un-restored card inherits the original flip anchor, INV-arbiter-5).
	if onWinner != nil && onWinner.flipHoldUntil.IsZero() == false {
		onWinner = a.applyFlipHoldUnlock(ls, req, bounds, onWinner)
	}

	// The the original's idempotent re-acquire (arbiter.py:822-824: "idempotent
	// re-acquire of one's own live lease" -> state "held", reused:True): a
	// requester presenting its own LIVE lease re-acquires it — ACTIVE or
	// released. The prior mg3 reading ("an ACTIVE own row stays refused") is
	// contradicted by the original: the actor releases at the job boundary and
	// acquires for the next, and a missed release (a restart) must NEVER
	// self-exile the actor from its own card. Live incident 2026-10-31: the
	// ghost row's acquire loop refreshed its own heartbeat and refused its
	// owner forever (the post-restart stall, all night).
	if candidate != nil && onWinner != nil && candidate.id == onWinner.id {
		onWinner = nil
	}

	// INV-arbiter-11: load and purge expired waiting claims on this card.
	// The claim's life is the THE ORIGINAL's demand-row life: waiters.read's
	// freshness is REFUSAL_FRESH_SECS=300 (arbiter.py:413), refreshed at
	// every acquire attempt (_write_card_demand, arbiter.py:822) — the legacy
	// 120s DEMAND_FRESH_SECS belongs to the retired flat demand.json, a
	// different mechanism. Purging at 120s made the 300s read window a lie
	// and killed the handoff fence mid-wait (live 2026-10-31: the fence died
	// before persona_a's 300s park ended and a P2 stole the card). The purge
	// window is exactly the window every read honors.
	purgeFresh := int(a.claimFresh(req.Card) / time.Second)
	if purgeFresh <= 0 {
		purgeFresh = bounds.DemandFresh
		if purgeFresh <= 0 {
			purgeFresh = 120
		}
	}
	a.purgeExpiredClaims(req.Card, now, purgeFresh)

	// INV-arbiter-12: a host-RAM exclusion admits against the host lock that
	// precedes every card lock. A refusal is the durable refusal residue like
	// every other named bucket (INV-arbiter-11: the waiting claim drives the
	// cooloff and the demand accounting), so it goes through refuse().
	kind, why, heldStop, admitted, fitLine := a.hostRAMDecide(req, onWinner)
	req.admittedRAM = admitted
	if kind == "" {
		sparedBy = why
		// AA-6 (CORE_REQUESTS 2026-11-26): the admission's fit line rides the
		// request so the granted claim line carries the ledger's figures, as a
		// refusal does.
		req.fitLine = fitLine
	} else {
		refusedWhy = why
		res := a.refuse(ls, req, bounds, kind)
		res.Grant = a.orphanExcludedStop(req, now)
		if heldStop != nil {
			res.Grant = heldStop
		}
		return res
	}

	// THE YIELD LAW (operator 2026-10-31: "persona_a killed it instead of
	// respecting it" — ARBITER-ONLY bar): an EXTERNAL (unit-less) requester
	// never flips a MANAGED holder off its card. The managed holder releases
	// at its own job boundary; the external request answers cooperative-yield
	// and re-offers later — never a preemptive stop of managed work. Managed
	// requesters keep every existing path (flip family included).
	// A RELEASED managed row is a restore-debt anchor, not a managed holder
	// (INV-arbiter-5): it takes the released-row path below, never this bar
	// (PLAN.md F3: after a park ended, the waiter was told to yield to a row
	// whose owner had already returned the card).
	if req.Unit == "" && onWinner != nil && onWinner.role != "" && !onWinner.released {
		// A REFUSAL, never cooperativeYield: that outcome ARM's the HOLDER's
		// yield at its boundary (the exact 2026-10-31 bug — a P2 external QC
		// call took the card from a P1 managed subagent at its turn end). The
		// external request queues like any other job — its waiting claim is
		// the demand record and the fence serves it in order later.
		//
		// THE IDLE-FLIP RULE (operator 2026-11-01): the law protects ACTIVE
		// managed work ("finish current turn") — the 2026-10-31 class. A
		// managed holder that is NOT in an active job (its warm-join park) is
		// holding the card as a courtesy cache: a SAME-OR-HIGHER-priority
		// external request flips it at this cycle instead of waiting out the
		// 300s park ("idle LLM blocks the render" ends here). Lower-priority
		// external demand still waits — the park's warmth survives the noise.
		//
		// THE STARVATION BOUND (2026-11-02): "lower-priority waits" is bounded
		// by the band wait window the scheduling law allows (the queue's,
		// INV-queue-6) — an external claim that has waited that long is
		// strong enough to flip an IDLE park whatever its priority. Live: a
		// P2 render waited behind a P1 park refreshed every ~85 s by a coder
		// session's chatter; the park never lapsed, so the wait was
		// unbounded. Active managed work is still never taken.
		// An acquire can reach this branch before the holder's next renewal.
		// It uses the same equal-priority boundary rule, even for batch leavers.
		strong := false
		if req.Priority == 1 && onWinner.priority == 1 {
			strong = a.equalExternalBoundaryReady(req.Card, onWinner, now)
		} else if !a.p1CoderClaimStands(req.Card, now) {
			strong = req.Priority <= onWinner.priority || a.externalStarved(req, bounds, now)
		}
		// THE BATCH-LEAVER RULE (docs/BATCH_RELEASE_PLAN.md item 3, R2): a PARKED
		// holder that left as a batch leaver (the batchLeaver mark: its last job
		// was batch and its model has no queued work; the mark is set at that
		// release, cleared by the next grant or by a new job starting on the
		// row — so while it stands the holder is a park, not a running job)
		// does not make a strong waiter wait out the 30 s idle-flip window:
		// the window assumes the model's next request is coming, and a batch's
		// end is known. The yield is delivered NOW (the actor ends its park at
		// its next renewal and the flip family completes the switch); the
		// release-side gates (the flip-hold defer, the restore grace) and the
		// grant-side flip hold are cleared by the same mark. An interactive
		// park, or a park whose model still has queued work (no mark), keeps
		// the window.
		batchLeaverFlip := strong && a.batchLeaver[req.Card] == onWinner.id
		if !batchLeaverFlip && strong && a.managedHolderIdle(onWinner, now) {
			res := a.cooperativeYield(ls, req, onWinner, bounds)
			// PLAN.md F3 (2026-11-04, O3): the idle-flip yield must reach the
			// parked holder. acceptYield marks only this cycle's copy and the
			// holder's renewal reports strictly-stronger demand only, so an
			// equal-priority external waiter was never delivered: the park ran
			// its full window and the card sat dark for 5–7 minutes. Persist
			// the yield on the row (Renew reads it back as idle_flip and the
			// actor ends its park on that tick, INV-execution-20) and send the
			// waiter back within the idle-flip interval, not the 300 s window.
			if res.State == "yielded" {
				if err := a.store.insert(onWinner, req.Card); err != nil {
					res = Result{State: refusalKindOther, Refusal: refuse(req, sprintf("yield not durable: %v", err))}
				} else {
					a.leaseEvent(req.Card, onWinner, "yield", yieldReasonIdleFlip, req.Owner, "INV-arbiter-3")
					res.YieldReason = yieldReasonIdleFlip
					if hint := a.cardManagedIdleFlip(req.Card); res.RetryAfter <= 0 || hint < res.RetryAfter {
						res.RetryAfter = hint
					}
					// Item 6: the interactive regime (the park's window stood —
					// an interactive turn's next request is expected).
					res.Rule = "release=interactive_hold"
				}
			}
			return res
		}
		if batchLeaverFlip {
			// The batch leaver flips at once: the yield is the instruction to
			// the holder (it ends its park at its next renewal), the flip
			// family takes the card from the best waiter at once. The retry
			// hint is the idle-flip interval (the holder's renewal cadence
			// ends the park well inside it).
			res := a.cooperativeYield(ls, req, onWinner, bounds)
			if res.State == "yielded" {
				if err := a.store.insert(onWinner, req.Card); err != nil {
					res = Result{State: refusalKindOther, Refusal: refuse(req, sprintf("yield not durable: %v", err))}
				} else {
					a.leaseEvent(req.Card, onWinner, "yield", yieldReasonIdleFlip+" (batch_done)", req.Owner, "BATCH_RELEASE_PLAN.md item 3")
					res.YieldReason = yieldReasonIdleFlip
					if hint := a.cardManagedIdleFlip(req.Card); res.RetryAfter <= 0 || hint < res.RetryAfter {
						res.RetryAfter = hint
					}
					// Item 6: the rule that governs this handoff — the batch's
					// end is known, so no warm hold stood (release=batch_done).
					res.Rule = "release=batch_done"
				}
			}
			return res
		}
		// The contract's named state for this case (arbiter.md: "an active
		// queue job holds the card ... let that job finish"), with its retry
		// hint, so the caller keeps its claim fresh. It was the unmapped
		// `other` until 2026-11-09, and persona_a stopped asking. Item 6: the
		// refusal names the rule that will govern the holder's handoff at its
		// job end (the card goes to the best waiter then, under that rule).
		res := a.refuse(ls, req, bounds, refusalKindQueueBusy)
		if r := a.holderHandoffRule(req.Card, onWinner, now); r != "" {
			res.Rule = r
		}
		return res
	}
	switch d, reason := ls.requestLease(candidate, onWinner); d {
	case decisionAccepted:
		return a.grant(ls, req, bounds, onWinner)
	case decisionYielded:
		return a.cooperativeYield(ls, req, onWinner, bounds)
	default: // decisionRefused
		return a.refuse(ls, req, bounds, reason)
	}
}

// waiterBar is the one place a request that no live holder stands in front of
// is weighed against the claims waiting on its card: "" lets it through, else
// the refusal kind. It runs BEFORE the load gate (grant.go) — the original's
// acquire order (arbiter.py:855-866: the reap, then the bar, then the grant)
// — so a request it refuses never stops the card's resident for itself.
func (a *Arbiter) waiterBar(req Request, onWinner *holder, now time.Time) string {
	if onWinner != nil {
		if !onWinner.released {
			return "" // a live holder: the cooperative rules own the verdict
		}
		// F2, a FOREIGN released row (a deferred-restore anchor,
		// INV-arbiter-5): a weaker request must not re-grab the card past it
		// while a strictly-stronger same-card waiter is queued — reference
		// rule 2 ("a weaker holder must never re-grab the card between a
		// release and the stronger job's acquisition",
		// stronger_waiter_refusal).
		loadedWork := a.runsLoadedModel(req)
		if _, ok := a.strongerDemandExcept(req.Card, req.Owner, req.Priority, now, func(c waitClaim) bool {
			return loadedWork && a.coolOffHolds(req.Card, c, now)
		}); ok {
			return refusalKindHigherPriorityWaiter
		}
	}
	// A released row in front changes nothing about the ties: the card is as
	// free as an empty one. Until 2026-11-11 a request over a released row
	// was weighed against stronger claims only, so after an external holder
	// yielded to a coder turn and released, its batch's next request took the
	// card back past the coder's claim.
	return a.handoffRefusal(req)
}

// handoffRefusal is the waiter bar on a card with no holder row in front of
// the requester (a free card, or the requester's own row): the retired
// system's stronger_waiter_refusal plus the 2026-10-31 coder-wins tie-break.
// "" = no refusal. Unreadable demand fails OPEN (an uncertain observation
// never refuses real work).
func (a *Arbiter) handoffRefusal(req Request) string {
	now := a.now()
	// A flip IN FLIGHT belongs to the job whose stop shipped: its own retry
	// completes the turn-over, and nobody else rides it. Until 2026-11-11 a
	// pending flip exempted EVERY requester: at 04:47:53 on 2026-11-10 the
	// card-2, just emptied for a P1 render (flip_pre_clear had deleted the
	// slot's row and the resident's stop had shipped), went to a P2 job five
	// seconds later. Until CO-18b it exempted every job of the flip's owner:
	// on 2026-11-13 the card-2 slot's P4 jobs rode the flip made for its P2
	// an excluded runtime job 49 times. (A tracker alone is not a flip in flight: PLAN.md
	// F4.)
	pending := ""
	if ft := a.flips[req.Card]; ft != nil {
		pending = ft.pendingFlip
	}
	flipJob := pending != "" && pending == claimID(req.Owner, req.JobID)
	row, ownRow, err := a.store.ownerState(req.Owner)
	if err != nil {
		ownRow = false // unreadable: the free-card rules below decide
	}
	// An own-row RESUME — the same job, or a request naming none (it can
	// start nothing; the slot actor always names its job) — is the original's
	// idempotent re-acquire (arbiter.py:822-824), never a free-card steal
	// (the churn pin TestRePlacementDoesNotBarQueuedRenderDemand).
	if ownRow && (req.JobID == "" || req.JobID == row.jobID) {
		return ""
	}
	// A managed job on its slot's own row, or behind its own flip, is the
	// QUEUE's next job: the queue orders its own jobs, so its claims are not
	// weighed against it (they stand for every queued job, the ones it is
	// holding back included).
	queueOrders := req.Unit != "" && (ownRow || flipJob)
	// Work on the card's loaded model is not kept off it by a stronger claim
	// the flip cool-off keeps off it anyway (coolOffHolds): it runs, and the
	// claim takes the card at a job boundary once the cool-off ends.
	loadedWork := a.runsLoadedModel(req)
	claims, err := a.store.waitClaims(req.Card, now, a.claimFresh(req.Card))
	if err != nil {
		return "" // unreadable demand fails OPEN
	}
	for _, c := range claims {
		// A two-card claim not ready for every card it needs bars nothing
		// here: the card serves other work meanwhile (claimReady).
		if c.Withdrawn || !a.claimReady(c, req.Card, now) {
			continue
		}
		// A claim the host refuses right now bars nothing (A-idle3). The host
		// decision reads /proc and the RAM ledger under this lock, so it is
		// asked only of a claim that would otherwise bar the request, never of
		// every waiting claim (review 2026-11-25: dozens of weaker render
		// claims each paid a full host decision on every acquire).
		hostRefuses := func() bool { return a.hostRefusesClaim(c, req.Card) }
		if c.OwnerID == req.Owner {
			// The owner's own claims are its queue's order, except the claim
			// of the job its flip is in flight for: a WEAKER job of the same
			// owner does not take the card past it (CO-18b). An equal one is
			// the queue's own order, like every managed tie: the queue may
			// never offer the flip job again (2026-11-25: the card-1 empty about
			// five minutes, six times, behind the claim of a job the queue was
			// not offering), and the equal job's grant is its own start.
			if c.ClaimID == pending && !flipJob && c.Priority < req.Priority && !hostRefuses() {
				return refusalKindHigherPriorityWaiter
			}
			continue
		}
		// THE HANDOFF — the original's stronger_waiter_refusal
		// (admission.py:25-31: `waiting[0] < priority` -> refused, "Release
		// does not erase its claim, so a fast weaker actor cannot steal the
		// handoff"): nothing takes the card past strictly-stronger waiting
		// demand, coder turn or not (operator 2026-11-11: "finished whatever
		// it had, yielded to the p1 ... and not started again until no p1s").
		// Live 2026-10-31: a P2 render stole the card-1 at the render boundary
		// while a P1 coder turn waited. 2026-11-10 04:52:16: the slot's next
		// P2 job took its released row back, and stopped the resident for
		// itself, with a P1 claim standing.
		if c.Priority < req.Priority {
			if queueOrders && c.Unit != "" {
				continue
			}
			if loadedWork && a.coolOffHolds(req.Card, c, now) {
				continue
			}
			if hostRefuses() {
				continue
			}
			return refusalKindHigherPriorityWaiter
		}
		// The ties. A flip in flight completes its owner's turn-over.
		if c.Priority == req.Priority && !flipJob && a.tieRefused(req, c, now) && !hostRefuses() {
			return refusalKindHigherPriorityWaiter
		}
	}
	return ""
}

// hostRefusesClaim reports whether the host's own admission (hostRAMDecide)
// refuses an EXTERNAL claim on card right now. Such a claim cannot take the
// card, so it keeps no other work off it (A-idle3, 2026-11-25: persona_a's P4
// claims answered `host_lock excluded_claim_owed` stood on the empty card-2 and
// its P4/P5 jobs were refused behind them, five minutes twice). It weighs only
// here, at the handoff: claimReady also serves the host turn's own claim walk,
// which this check reads. A managed claim's host admission is its slot's
// business: the queue orders it.
func (a *Arbiter) hostRefusesClaim(c waitClaim, card string) bool {
	if c.Unit != "" {
		return false
	}
	kind, _, _, _, _ := a.hostRAMDecide(Request{
		Card: card, Owner: c.OwnerID, JobID: c.JobID, Priority: c.Priority, HostRAMBytes: c.HostRAMBytes,
	}, nil)
	return kind == refusalKindHostLock
}

// tieRefused weighs one EQUAL-priority claim of another owner against a
// request for a card nobody holds (docs/contracts/arbiter.md "Who gets the
// card", rules 3 and 4). Managed against managed is the queue's own order and
// external against external is first come: neither is refused here.
func (a *Arbiter) tieRefused(req Request, c waitClaim, now time.Time) bool {
	switch {
	case req.Unit == "" && c.Unit != "":
		// The operator's tie-break (2026-10-31, "Coder P1 vs Persona-A P1 —
		// coder always wins, but the current persona_a job finishes"): an
		// external request never takes the card over a coder turn's claim.
		return a.coderClaim(c)
	case req.Unit != "" && c.Unit == "":
		// The other side (coderturn.go, group.go): a managed job that is not
		// a coder turn does not take the card over an equal external claim —
		// the external batch keeps it — until the job's own wait is past the
		// band wait window. (An LLM batch keeps its card by not yielding it,
		// llmbatch.go; a card it has released is the external claim's.)
		return !a.managedGrace(req.JobID) && !a.requestStarved(req, now)
	}
	return false
}

// hostLockAcquire enforces INV-arbiter-12: an excluded model admits against the
// host lock, which serializes its admission against card leases and, once held,
// blocks admission on ALL cards. The lock is DERIVED state (hostlock.go): held
// exactly while a live exclusion-class lease exists — released, expired and
// dead holders never hold it. It returns "" (no host-lock refusal) or the
// refusal kind (refusalKindHostLock), with the fact that refused it for the
// journal (`why`). The caller proceeds to the normal lease decision on "";
// there `why` is the exclusion holder a spare runs beside, "" for none.
//
// The class is the request's resident UNIT (Unit — the queue-published unit's
// rule): a request naming no unit is never
// exclusion-classed here (the recorded lease row's own unit is the row-side
// source, hostlock.go).
func (a *Arbiter) hostLockAcquire(ls *leaseState, req Request, onWinner *holder, bounds config.ArbiterBounds) (kind, why string) {
	kind, why, _ = a.hostLockDecide(ls, req, onWinner, bounds)
	return kind, why
}

// hostLockDecide is hostLockAcquire plus the stop record a held card's refusal
// carries (heldcards.go): the loaded runtime of a card the admission holds.
func (a *Arbiter) hostLockDecide(ls *leaseState, req Request, onWinner *holder, bounds config.ArbiterBounds) (kind, why string, stop *wire.RuntimeGrant) {
	kind, why, stop, _, _ = a.hostRAMDecide(req, onWinner)
	return kind, why, stop
}

// blanketWhy is INV-arbiter-12's answer for a non-excluded request ("" admits):
// an active exclusion on ANY card (the host lock precedes every card lock), an
// excluded runtime still loaded, Comfy's eviction under way, or an excluded
// claim the host is owed to.
func (a *Arbiter) blanketWhy(req Request, heldBy string, now time.Time) string {
	if heldBy != "" {
		return "held_by=" + heldBy
	}
	// The unit may hold the RAM after its lease ended (hostlock.go).
	if runtime, err := a.loadedExcludedRuntime(); err != nil {
		return "excluded_residency_unreadable"
	} else if runtime != "" {
		return "excluded_loaded=" + runtime
	}
	if req.Unit == "" && a.evicting {
		return "external_evicting"
	}
	// The host's turn (CO-66): an external request for a new job does not
	// take a card past an excluded claim the host is owed to.
	if req.Unit == "" {
		if c, ok := a.hostTurnBars(req, now); ok {
			return "excluded_claim_owed=" + c.OwnerID
		}
	}
	return ""
}

// hostRAMDecide is the host's admission (INV-arbiter-12 as amended by
// INV-arbiter-13): hostLockDecide plus the host RAM the ledger admitted the
// request against (0 when the ledger did not weigh it) plus the admission's fit
// line (AA-6: a grant logs its fit numbers as a refusal does). The fit line is
// carried on the admit path only (kind == ""); every refusal returns "" — a
// refusal already names its figures in why.
func (a *Arbiter) hostRAMDecide(req Request, onWinner *holder) (kind, why string, stop *wire.RuntimeGrant, admitted int64, fitLine string) {
	excluded := a.isExcluded(req.Unit)
	now := a.now()
	heldBy := a.hostLockHolder(now)
	if !excluded {
		// A card an excluded runtime holds is owed to its standing claim the
		// way the claim's own card would be: before the spare, which would
		// otherwise keep the card loaded under it (heldcards.go).
		if c, ok := a.heldClaimOwed(req, now); ok {
			return refusalKindHostLock, "held_card_owed=" + c.OwnerID, nil, 0, ""
		}
		// A managed request riding the runtime its card already has loaded takes
		// no host RAM, so it runs beside the exclusion (hostLockSpares). Beside
		// a held lock the caller logs the spare when the request is granted.
		if a.hostLockSpares(req.Card, req.Unit, now) {
			return "", heldBy, nil, 0, ""
		}
		// A managed request whose registry declaration is 0 takes no host RAM
		// either (operator ruling 2026-12-04: "model-1 does not require RAM
		// afaik"): on a card no live exclusion holds, it runs beside the
		// exclusion (zeroRAMSpares). Beside a held lock the caller logs the
		// spare when the request is granted.
		if a.zeroRAMSpares(req.Card, req.Unit, now) {
			// The zero declaration took no fit; the line says so honestly
			// (AA-6: a grant logs its figures as a refusal does).
			return "", heldBy, nil, 0, "host_ram_undeclared_need=0"
		}
		why := a.blanketWhy(req, heldBy, now)
		if why == "" {
			return "", "", nil, 0, ""
		}
		// INV-arbiter-13: a borrower that declared its need is weighed by the
		// ledger where the blanket rule refuses it, and only there: declaring
		// is never worse than not declaring (persona_a-61, 2026-11-14: a declared
		// render would have been refused on an idle host that grants it
		// undeclared).
		if a.declaredExternal(req) {
			kind, why, fitLine = a.ledgerExternalDecide(req, now)
			return kind, why, nil, 0, fitLine
		}
		return refusalKindHostLock, why, nil, 0, ""
	}
	// An excluded admission. Re-acquiring by the same owner is an admit.
	if onWinner != nil && onWinner.id == req.Owner {
		return "", "", nil, 0, ""
	}
	if heldBy != "" && heldBy != req.Owner {
		// INV-arbiter-12: a different excluded entity holds the lock, or a
		// non-excluded resident is rendering on the card — blocked.
		return refusalKindHostLock, "held_by=" + heldBy, nil, 0, ""
	}
	// INV-arbiter-13: with the ledger on, the excluded admission is weighed by
	// it (ledgerExcludedDecide); the rules below are INV-arbiter-12's blanket.
	if a.ledgerOn() {
		return a.ledgerExcludedDecide(req, now)
	}
	// One fact at a time, in this order: the eviction starts only when no
	// external lease is live.
	if a.externalLeaseLive(now) {
		return refusalKindHostLock, "external_lease_live", nil, 0, ""
	}
	if a.evictExternal() {
		return refusalKindHostLock, "external_evicting", nil, 0, ""
	}
	if a.gpuWorkObserved() {
		return refusalKindHostLock, "gpu_work_observed", nil, 0, ""
	}
	// Every card the runtime holds besides its own is empty first; it never
	// starts half-placed (heldcards.go).
	if why, stop := a.heldCardsEmpty(req, now); why != "" {
		return refusalKindHostLock, why, stop, 0, ""
	}
	// Card is free of other holders: the exclusion may take the card.
	return "", "", nil, 0, ""
}

// runtimeGrant mints the arbiter's runtime decision record for one decided
// action on an entry's runtime (INV-arbiter-4/5's start/stop/flip decision in
// transportable form — the D15 runtime.grant event's source, Result.Grant).
// The runtime identity is the entry's RESIDENT runtime from the registry
// (config truth — the identity the arbiter decided on; never a caller model
// name, INV-config-5), UNLESS the caller names the decided runtime itself:
// a stop of a unit that is not the configured resident names THAT unit
// (the holder's role; the plane's loaded report; the surrendering runtime).
// The 2026-12-10 wedge: the flip's stop record named the configured resident
// by reflex while a swappable peer held the card's VRAM with no lease row —
// the plane stopped a runtime that was already stopped, the peer stayed
// loaded, and the flip re-fired every 5 s for ten hours
// (docs/FINDINGS-card-a-flip-wedge-20261210.md). The decision always knew the
// unit to stop (flipWarrants' stopUnit); the record disagreed. A named
// identity is registry truth the same as the resident (a config key); a
// record whose identity cannot be completed (a payload its own Validate
// rejects) is NEVER minted — a guessed identity would be authority nobody
// authorized. The consequence is fail-safe: no record reaches the start
// transaction, so the start refuses rather than guessing.
func (a *Arbiter) runtimeGrant(card, runtime, kind, grantID, jobID string, expiry time.Time, stopped []string) (*wire.RuntimeGrant, string) {
	if runtime == "" {
		c, ok := a.reg.Card(card)
		if !ok {
			return nil, sprintf("runtime_record_invalid: card %s is not a registered card", card)
		}
		runtime = c.ResidentModelKey()
	}
	return a.runtimeRecord(card, runtime, kind, grantID, jobID, expiry, stopped)
}

// excludedPeerRuntime is the runtime a grant's record names when the request
// demands a host-RAM-excluded member of the card's serve set (config truth
// twice over), "" otherwise. The resident's own exclusion keeps the resident
// form, whose identity is the same key.
func (a *Arbiter) excludedPeerRuntime(card, unit string) string {
	c, ok := a.reg.Card(card)
	if !ok || unit == c.ResidentModelKey() || !c.Serves(unit) || !a.isExcluded(unit) {
		return ""
	}
	return unit
}

// runtimeRecord mints one validated decision record for a registered runtime
// (review 2026-12-11 blocker 4: the mint is TOTAL and REASONED). It
// returns (g, "") on success and (nil, why) where why names the refusal:
// the card names no runtime, the card is not registered, the runtime is not a
// member of the card's serve set (the registry boundary where a managed
// runtime is required — check membership there, the review's rule), or the
// record's own Validate rejects it (the UNDERLYING validation reason carried,
// never swallowed into a generic nil).
func (a *Arbiter) runtimeRecord(card, runtime, kind, grantID, jobID string, expiry time.Time, stopped []string) (*wire.RuntimeGrant, string) {
	c, ok := a.reg.Card(card)
	if !ok {
		return nil, sprintf("runtime_record_invalid: card %s is not a registered card", card)
	}
	if runtime == "" {
		// A record that names no runtime the registry can mint: the card has
		// no registered resident or lane key to fall back to, so the start
		// transaction would have nothing to consume (AA-6).
		return nil, sprintf("runtime_record_invalid: the card names no runtime the registry can mint (card %s has no registered resident or lane key)", card)
	}
	if kind != wire.RuntimeDecisionStop && !c.Serves(runtime) {
		// review 2026-12-11 blocker 4: the membership check is the
		// registry boundary a START or SWITCH record rides on — the runtime
		// being started must be one the registry can mint, or the record's
		// identity names nothing the start transaction could consume (the
		// 2026-11-26 granted-but-started-nothing class). A runtime the card
		// serves (its resident key or a swappable peer) is mintable; so is any
		// model the registry declares (an exclusion-class unit runs as its own
		// managed unit beside a lock on a card the exclusion neither serves nor
		// holds — the 2026-12-04 zero-RAM-spare ruling). An undeclared, unserved
		// name is refused. STOP decisions are EXEMPT: a stop names the runtime
		// that holds the card (a loaded peer the residency reporter names) and
		// carries no start authority, so the boundary never gates it.
		if _, declared := a.reg.Model(runtime); !declared {
			return nil, sprintf("runtime_record_invalid: runtime %s is not a registered runtime of card %s", runtime, card)
		}
	}
	units := make([]string, 0, len(stopped))
	for _, u := range stopped {
		if u != "" {
			units = append(units, u)
		}
	}
	g := &wire.RuntimeGrant{
		Entry:        card,
		Runtime:      runtime,
		Decision:     kind,
		GrantID:      grantID,
		JobID:        jobID,
		StoppedUnits: units,
	}
	if !expiry.IsZero() {
		g.ExpiresAt = float64(expiry.Unix())
	}
	if err := g.Validate(); err != nil {
		return nil, sprintf("runtime_record_invalid: %s", err)
	}
	return g, ""
}

// grant admits the requester, yielding or reaping the prior holder as needed and
// proving VRAM before the grant (INV-arbiter-3, INV-arbiter-5, INV-arbiter-6).
