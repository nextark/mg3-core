package arbiter

import (
	"fmt"
	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
	"time"
)

func (a *Arbiter) grant(ls *leaseState, req Request, bounds config.ArbiterBounds, onWinner *holder) Result {
	now := a.now()

	// THE WAITER BAR comes first — the original's acquire order (: 855-866: the reap, then the bar, then the grant). Until 2026-11-11 it ran
	// after the load gate below, so a request the bar was about to refuse had
	// already stopped the card's resident for itself (2026-11-10 04:52:14: a
	// P2 job's flip stopped the freshly restored card-2 resident with a P1 claim
	// standing).
	if reason := a.waiterBar(req, onWinner, now); reason != "" {
		return a.refuse(ls, req, bounds, reason)
	}

	// THE OPERATOR CARD LOCK (the card-lock design note point 6): a card the
	// operator has pinned to a named model refuses any request that would
	// switch it. The gate runs AFTER the waiter bar (a lock-unit request stays
	// subject to the normal priority bar — the lock pins the MODEL, not a
	// priority) and BEFORE the warm-adopt/flip section (that is what stops the
	// resident for a non-lock unit). cardLockAllows reads req.Unit DIRECTLY
	// (never laneUnit): a same-unit request passes (L1 — the lock never
	// deadlocks its own model's work); a different managed unit and a unit-less
	// request on a card whose loaded report is not the locked unit are refused
	// card_locked. The refusal leaves the claim standing like every other wait
	// (INV-arbiter-11) and names the lock's own substance.
	if allow, locked := a.cardLockAllows(ls.card, req); locked && !allow {
		if lock, ok := a.cardLocked(ls.card); ok {
			if err := a.standWaiting(ls, req); err != nil {
				return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
			}
			return Result{State: refusalKindCardLocked, RetryAfter: a.askAgainHint(ls.card),
				Refusal: refuse(req, lockRefusal(lock))}
		}
	}

	// THE RESTART PENDING GATE (restart.go): a config-driven resident restart
	// stands as a bounded window, minted at the demand arrival. While it stands the
	// card is CLOSED to a model change: a model-changing demand (a different model,
	// or a unit-less borrower) is refused `restart_pending` and leaves its durable
	// claim standing (INV-arbiter-11) — the hold STANDS across the restart instead
	// of being released like a plain stop (the row's defect: the released hold let a
	// queued different-model job flip the card seven times in 25 minutes). A demand
	// for the restarting unit's OWN model passes the gate and lands at the warm adopt
	// the moment the unit is back. The gate never mints a flip, a stop decision or a
	// stop-record (the drain proof belongs to the plane; the `stoppedUnits` record
	// keys on arbiter stops, and a restart is not one).
	if rec, remaining := a.restartPending(ls.card, req, now); !rec.at.IsZero() {
		if err := a.standWaiting(ls, req); err != nil {
			return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
		}
		return Result{State: "busy",
			RetryAfter: min(remaining, a.askAgainHint(ls.card)),
			Refusal:    refuse(req, sprintf("restart_pending: %s is restarting (%s left); the card's model is being restored", rec.model, remaining)),
			// The refusal names the rule it used (the journal reads it back —
			// release=restart_pending): the hold states its WHY, not a bare busy.
			Rule: "release=restart_pending"}
	}

	// THE WARM ADOPT'S COOL-OFF (operator 2026-12-06: "a p5 has to give much
	// more time cooloff (and used to) to a p1 before a p5 takes it after a p1
	// last turn ended"). The flip cool-off bars a strictly weaker requester
	// from FLIPPING the hot resident out; the warm-adopt path ran ON the
	// resident with no cool-off check at all, so a P5 slipped onto the card in
	// the second between a coder turn's end and its follow-up's admission
	// (2026-12-06 17:19:46: the P1's turn ended, a P5 root-work job took the
	// card-2's resident the same second, ran 24 s, and the coder's follow-up
	// waited 23 s and paid a 105 s cold prefill). The operator's rule is the
	// cool-off's own rule (2026-10-29: "a P1 coding job should not yield to a
	// P2 persona_a"): a strictly weaker requester waits out the hot model's
	// cool-off whether it would flip it or adopt it. Equal-or-stronger work is
	// never held (the model-switch economy and the P1's own return are
	// unaffected); the refusal leaves its claim standing like every other wait
	// (INV-arbiter-11), so the coder's follow-up is offered at the next pass
	// and the P5 retries when the window ends.
	if a.adoptsResident(ls.card, req) {
		if until := a.coolOffUntil(ls.card, req.Priority, req.Unit == "", now); !until.IsZero() {
			if err := a.standWaiting(ls, req); err != nil {
				return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
			}
			return Result{State: "busy",
				RetryAfter: min(until.Sub(now), a.askAgainHint(ls.card)),
				Refusal:    refuse(req, "flip cool-off: the resident's model is hot (its unit served demand inside the cool-off window)"),
				// Item 6: the refusal names the rule it used (the
				// journal reads it back — release=cooloff).
				Rule: "release=cooloff"}
		}
	}

	// THE WARM ADOPT (resident_flip.go's adoptsResident — the ported / rule: "residency itself is not activity"): a demand naming the card's own LOADED resident runs ON that
	// resident — nothing loads and nothing stops, so neither the VRAM floor
	// (INV-arbiter-6's load gate) nor the flip applies. Every other demand
	// (an unnamed borrower, a cold card, another runtime) takes the load gate
	// below unchanged.
	if !a.adoptsResident(ls.card, req) {
		// INV-arbiter-6: before loading a card — empty or via flip — positively prove
		// exact-card free VRAM at the effective floor (the greater of the card floor
		// and the request's min_vram_mb); unreadable or below-floor stays fenced.
		// Proved once, before any yield or flip decision, so an empty card is not
		// loaded on a reading the arbiter cannot trust.
		//
		// THE FLIP TRIGGER (2026-10-29): a non-adopting demand over an ACTIVE
		// managed resident always takes this path — the original's acquire
		// (`stop_q6_and_prove_free`) stopped its resident before granting,
		// regardless of the requester's declared floor. A borrower request
		// (min_vram undeclared) must never load onto the resident's VRAM: it
		// dies at model-init and leaks its lease (the grant-then-die zombie
		// loop). The floor gate alone could not see that (free >= a trivial
		// floor), so residency itself is the trigger.
		floor := a.effectiveFloor(ls.card, req)
		// NOTE (documented leftover, reviewer minor): the flip trigger below
		// still requires onWinner == nil, so a RELEASED winner + active resident +
		// below-floor VRAM reads insufficient_vram instead of taking the flip. A
		// released winner is a non-competitor (F1), so ideally the flip would
		// trigger for it too (onWinner == nil || onWinner.released). That is not a
		// clean one-liner here: the released row is only reaped after the grant is
		// durable (F3), so it is still non-nil at this gate, and the flip path
		// early-returns "busy" before the released-row handling below. Aligning it
		// means reordering the reap ahead of the flip, which would break F3's
		// atomicity — so it is left as a known, bounded gap rather than risk that.
		free, err := a.probeVRAM(ls.card, floor, now)
		a.noteVRAMFence(ls.card, req.Owner, "grant_fenced", err)
		if err != nil || free < floor ||
			(err == nil && (onWinner == nil || onWinner.released || onWinner.yielded) &&
				a.residentActive(ls.card) && a.flipWarrants(ls.card, req, onWinner)) {
			// RESIDENT FLIP — the ported turn-taking of the retired arbiter's
			// acquire (gpu_arbiter: `stop_q6_and_prove_free` / `_stop_resident`, called from its acquire path): when the card's
			// managed resident is what holds the VRAM and no live lease holder
			// stands in front, the arbiter stops its own resident and re-proves
			// free VRAM before granting — ONE grant family (the stop carries the
			// grant identity). The requester still verifies before use (the old
			// surface's own rule). An UNREADABLE probe never flips
			// (INV-arbiter-6: unreadable stays fenced); a live holder is never
			// stopped here (the cooperative paths above own that case).
			if err == nil && (onWinner == nil || onWinner.released || onWinner.yielded) &&
				a.residentActive(ls.card) {
				if req.QueueTurn == QueueWaiting {
					return a.waitForFlip(ls, req, a.askAgainHint(req.Card), "queue has not offered this job to this card")
				}
				if flip := a.flips[ls.card]; flip != nil && now.Before(flip.stopRetryUntil) {
					return a.waitForFlip(ls, req, flip.stopRetryUntil.Sub(now), "queue handoff is stopping the resident")
				}
				// THE CROSS-RUNTIME HANDOFF GRACE (operator 2026-12-09):
				// an equal-or-weaker flip of a runtime that served
				// interactive work inside the card's cool-off window
				// waits it out — the card-2's OCuLink reload (measured
				// 81 s) is the cost the grace justifies, and the
				// incumbent coder's follow-up (21 s after its turn
				// end, past the 20 s tool gap) must not pay it.
				// Strictly stronger demand switches at once; a
				// unit-less external borrower keeps the flip cool-off
				// above (persona_a's law). Like every wait, the refusal
				// leaves the claim standing (INV-arbiter-11).
				if until := a.crossRuntimeGrace(ls.card, req, now); !until.IsZero() {
					if err := a.standWaiting(ls, req); err != nil {
						return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
					}
					return Result{State: "busy",
						RetryAfter: min(until.Sub(now), a.askAgainHint(ls.card)),
						Refusal:    refuse(req, "cross-runtime grace: the loaded runtime served interactive work inside the cool-off window"),
						Rule:       "release=cross_runtime_grace"}
				}
				// Operator invariant 2026-10-30 (self-recovery): the flip must
				// fire whenever queued demand needs the card and the only thing
				// on it is a non-competitor holder row (released or already
				// cooperatively yielded). F3-safe pre-clear: note the restore
				// debt and reap the row BEFORE the flip, exactly like the
				// released-row grant path — no debt-less destruction.
				if onWinner != nil {
					a.notePendingRestore(ls.card, onWinner.id, onWinner.flipAnchorTS)
					a.leaseEvent(ls.card, onWinner, "reap", "flip_pre_clear", req.Owner, "INV-arbiter-5")
					ls.reap(onWinner.id)
					_ = a.store.delete(onWinner.id)
					onWinner = nil
				}
				// The flip cool-off (operator ruling 2026-10-29): a hot
				// resident's model is not flipped out for strictly
				// lower-priority work while its unit served demand within
				// flip cool-off — "a P1 coding job should not yield to a P2
				// persona_a... an expensive model switch" (config data with a
				// compiled default: helpers.go cardFlipCooloff). Equal-or-
				// higher demand still switches (the model-switch economy).
				// It is a wait like any refusal (CO-66b): the requester's
				// claim stands, and the hint never sends it past that
				// claim's life (the flip hold's rule below).
				if until := a.coolOffUntil(ls.card, req.Priority, req.Unit == "", now); !until.IsZero() {
					if err := a.standWaiting(ls, req); err != nil {
						return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
					}
					return Result{State: "busy",
						RetryAfter: min(until.Sub(now), a.askAgainHint(ls.card)),
						Refusal:    refuse(req, "flip cool-off: the resident's model is hot (its unit served demand inside the cool-off window)"),
						// Item 6: the refusal names the rule it used (the
						// journal reads it back — release=cooloff).
						Rule: "release=cooloff"}
				}
				// THE BATCH MORE-GAP: a batch job
				// that just ended with more: true keeps its model loaded for at
				// most the card's batch_gap_secs against a WEAKER flip — its next
				// call, while the model is still warm, never pays a model load.
				// A stronger or equal waiter ships at once (more never outranks
				// it). It is a wait like the cool-off: the requester's claim
				// stands and the hint sends it no further than the gap's end.
				if rem := a.batchMoreHold(ls.card, req.Priority, now); rem > 0 {
					if err := a.standWaiting(ls, req); err != nil {
						return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
					}
					return Result{State: "busy",
						RetryAfter: min(rem, a.askAgainHint(ls.card)),
						Refusal:    refuse(req, "batch more-gap: the batch's next call is expected; its model stays loaded for at most the card's batch_gap_secs"),
						// Item 6: the rule the refusal used (release=batch_gap
						// — the more: true hint keeps the model for at most the
						// gap; a stronger waiter ships at once, so this holds
						// a strictly weaker flip only).
						Rule: "release=batch_gap"}
				}
				if c, ok := a.reg.Card(ls.card); ok && c.ResidentModelKey() != "" {
					// PREEMPT_REQUIRE_BACKING (the original):
					// a grant that would stop a loaded resident must carry
					// live work backing — a live owner PID (verified exactly
					// like the resident path) or a claimed active job id.
					// Dead holders never preempt and never hold; absent
					// holders do not preempt at all.
					if backed, err := a.flipBacked(req); err != nil || !backed {
						return Result{State: refusalKindHolderUnproven, RetryAfter: retryFlipSecs * time.Second,
							Refusal: refuse(req, stoppedReason(refusalKindHolderUnproven))}
					}
					// INV-arbiter-5's grant-side gate (the refusal table's
					// `deferred (flip_hysteresis)`: "recent flip with pending
					// same-card resident demand"): inside the flip-hold
					// window the flip is the INSTRUCTED busy ONLY while
					// same-card resident work waits. Idle weights alone do
					// not block a live borrower (the original's own rule).
					// THE BATCH-LEAVER RULE (R2):
					// a card whose most recent holder left as a batch leaver (its
					// job done, its model's queue empty) does not bar a flip
					// behind the flip hold — the hold's "a flip should stick"
					// assumes the model's next request is coming, and a batch's
					// end is known. The switch goes to the best waiter at once;
					// a coder turn's card, or a batch holder whose model still has
					// queued work, keeps the hold.
					if hold := a.flipHoldRemaining(ls.card, now); hold > 0 && a.batchLeaver[ls.card] == "" && a.residentDemandBlocksFlip(ls.card, req) {
						// INV-arbiter-5: the flip hold is the INSTRUCTED busy
						// between flips (flip_hold_secs) — never a silent wait.
						// It is a wait like any refusal (CO-60): the
						// requester's claim stands, and the hint never sends
						// it past that claim's life (flip_hold_secs 600 against
						// refusal_fresh_secs 300 on both live cards).
						if err := a.standWaiting(ls, req); err != nil {
							return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
						}
						return Result{State: "busy", RetryAfter: min(hold, a.askAgainHint(ls.card)),
							Refusal: refuse(req, "flip hold"),
							// Item 6: the rule that stands the flip hold (the
							// batch-leaver gate above means the card's last
							// holder is NOT a batch leaver — an interactive
							// turn, or a batch holder whose model still has
							// queued work: its warm holds stand).
							Rule: "release=interactive_hold"}
					}
					// THE RANK GATE: a unit-less (external) requester may not
					// flip the resident over a LIVE coder claim of strictly
					// stronger rank — a coder never yields to an external
					// requester at the same priority (the rank model: coder P1 =
					// 10 beats external P1 = 15). The resident is a readiness
					// mechanism, not a flip-flop: with the queue non-empty the
					// decision is priority + grace, not whoever's model is
					// loaded. It stands AFTER the flip hold (the hold's own
					// refusal names itself, externalwhy_test) and BEFORE the
					// flip. The refusal leaves the external's claim standing
					// (INV-arbiter-11) and names the rule; the managed claim
					// proceeds on its own dispatch (adopts the resident, or does
					// its own rank-correct flip).
					if a.externalFlipBlockedByStrongerClaim(ls.card, req, now) {
						if err := a.standWaiting(ls, req); err != nil {
							return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
						}
						return Result{State: "busy", RetryAfter: a.askAgainHint(ls.card),
							Refusal: refuse(req, "a stronger managed claim stands: the coder's turn holds the card"),
							Rule:    "release=rank_gate"}
					}
					// THE FLIP (the ported turn-taking — the retired acquire
					// stops the resident and tells the requester "go for it"):
					// ONE grant family. The stop decision rides the Result; the
					// gateway's existing forwardDecision ships it to the
					// execution plane; the instructed retry lands after the
					// teardown and THAT grant carries stopped_units (the
					// release-side restore brings the resident back). The
					// requester verifies VRAM before use — the old surface's own
					// rule ("verify rather than trust").
					//
					// The flip's answer is a wait like any refusal, so it
					// leaves the same durable claim (INV-arbiter-11). Without
					// it a requester whose first contact was the flip had
					// nothing standing while the card emptied for it, and the
					// waiter bar could not see whose card it was.
					if err := a.standWaiting(ls, req); err != nil {
						return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
					}
					// The stop names the unit that HOLDS the card — the same
					// precedence flipWarrants' stopUnit already decided the
					// flip on (the loaded runtime, else the configured
					// resident): a stop record naming the resident by reflex
					// while a peer held the VRAM stopped nothing and the flip
					// re-fired forever (2026-12-10, ten hours; FINDINGS-
					// card-a-flip-wedge).
					stopTarget := ls.card
					if c, ok := a.reg.Card(ls.card); ok {
						stopTarget = c.ResidentModelKey()
					}
					if loaded := a.loadedRuntimeKey(ls.card); loaded != "" {
						stopTarget = loaded
					}
					if onWinner != nil && onWinner.role != "" {
						stopTarget = a.laneUnit(ls.card, onWinner.role)
					}
					stopTTL := time.Duration(req.TTLSeconds) * time.Second
					if req.QueueTurn == QueueOffered {
						stopTTL = min(stopTTL, flipStopRetry)
					}
					grant, why := a.runtimeGrant(ls.card, stopTarget, wire.RuntimeDecisionStop, req.Owner, req.JobID,
						now.Add(stopTTL), nil)
					if grant == nil {
						// The record could not be completed (a registry the
						// card cannot mint): the named why rides one journal
						// line; the flip's own answer stands (busy, retry
						// after the stop).
						a.leaseEvent(ls.card, &holder{id: req.Owner}, "runtime_record_invalid", why, req.Owner, "INV-arbiter-4")
					} else {
						a.disarmResident(ls.card)
						a.markPendingFlip(ls.card, req)
						// ROW L52: the arbiter's OWN stop of the unit is on
						// record, so the job-terminal seam releases the stopped
						// unit's lease at its stop instead of leaving the claim
						// to outlive the failed run to a dead-reap (stoprecord.go).
						// THE KEY SPACE IS ONE: the stop's resolved runtime (the
						// wedge-ruled identity the wire names). The pre-clear
						// above reaped every row (released/yielded included), so
						// no row role exists at this mint: the stop names the
						// resident (or the loaded peer) — the unit whose row the
						// seam releases, the resident's key IS a resident row's
						// role — and a peer wedge stop with no row names the peer
						// it stopped. The row-role alignment the terminal seam
						// needs lives where a row exists: buildGrantRecord's stop
						// family (the surrendering row's own role), the held-card
						// and host-lock mints (the loaded runtime / the excluded
						// unit's own key). The review's F1 (2026-12-16) traced
						// every mint against the read/clear key space: no
						// reachable mint diverges.
						a.noteStoppedUnit(ls.card, grant.Runtime, grant.GrantID, grant.JobID, now)
					}
					// Item 6: the rule that governs the holder's handoff. A
					// pre-cleared or already-released row left its rule behind
					// as the batch-leaver mark (its release set it; the mark
					// stands until the card's next grant), so the mark is the
					// record there. A still-running (yielded) holder names its
					// OWN prospective handoff rule at its job's end.
					var rule string
					if onWinner == nil || onWinner.released {
						rule = a.releaseRule(ls.card)
					} else {
						rule = a.holderHandoffRule(ls.card, onWinner, now)
					}
					res := Result{State: "busy", RetryAfter: flipStopRetry, Grant: grant,
						Refusal: refuse(req, "flip: the card's resident is being stopped")}
					res.Rule = rule
					return res
				}
			}
			// A wait like the flip's own answer, so it leaves the same durable claim
			// (INV-arbiter-11). Until 2026-11-18 it left none: at 09:42:34 a P2 handoff
			// claim answered here while the card emptied was passed 1.7 s later by a
			// P4 job, and waited two minutes for it.
			if err := a.standWaiting(ls, req); err != nil {
				return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
			}
			return Result{State: refusalKindInsufficientVRAM, RetryAfter: retryFlipSecs * time.Second, Refusal: refuse(req, stoppedReason(refusalKindInsufficientVRAM))}
		}
	}

	// A RELEASED holder is a deferred-restore anchor (INV-arbiter-5), not a live
	// competitor (requestLease already routed equal-or-lower AND strictly-more-
	// urgent work past it; the waiter bar above already weighed the claims).
	if onWinner != nil && onWinner.released {
		// F1/F3: grant outright (the released row is a non-competitor). Reap it
		// only once the grant is durable so applyGrant's fallible early returns
		// leave the row intact (F3), and note the owed restore before reaping
		// (the symmetric unlock path does the same at restore.go:152-157) so a
		// released row carrying a flip-debt anchor is never destroyed debt-less.
		res := a.applyGrant(ls, req, bounds, nil, nil)
		if res.State != "granted" {
			return res // fallible early return: released row intact (F3)
		}
		a.notePendingRestore(ls.card, onWinner.id, onWinner.flipAnchorTS)
		a.leaseEvent(ls.card, onWinner, "reap", "released_row_regrant", req.Owner, "INV-arbiter-5")
		ls.reap(onWinner.id)
		_ = a.store.delete(onWinner.id)
		return res
	}

	// No live holder -> grant outright (clearing any dead holder on the card).
	if onWinner == nil {
		// The warm adopt is an ordinary grant onto the loaded resident: it
		// never consumes a flip family (the family's stopped_units belong to
		// its borrower's release-side restore).
		if !a.adoptsResident(ls.card, req) && a.takePendingFlip(ls.card, req) {
			if c, ok := a.reg.Card(ls.card); ok && c.ResidentModelKey() != "" {
				// The flip's grant: the stop shipped under this owner; the
				// row carries stopped_units so the release restores.
				res := a.applyGrant(ls, req, bounds, nil, []string{c.ResidentModelKey()})
				// The queue's first offer already sent the stop. The retry has
				// proved the card clear; preserve restore debt without repeating it.
				if req.QueueTurn == QueueOffered && res.Grant != nil && res.Grant.Decision == wire.RuntimeDecisionStop {
					res.Grant = nil
				}
				return res
			}
		}
		return a.applyGrant(ls, req, bounds, nil, nil)
	}

	// A live holder must cooperate (INV-arbiter-3): it yields for a strictly
	// more-urgent requester. If its window has closed, that is not an accept.
	// Operator invariant 2026-10-30: a strictly-more-urgent requester is never
	// sent away by a weaker holder's expired cooperative window — the window is
	// re-armed through the normal acceptYield path below, so the holder yields
	// at its bounded step and the stronger request proceeds on its retry.
	// (Previously this refused still_expiring "holder has not offered yield",
	// which starved P1 renders behind P3 chat residency indefinitely.)

	// An excluded holder reports a host-RAM-priority yield for a stronger P1
	// (INV-arbiter-12) instead of an ordinary yield. The retry hint is the same
	// as every waiting answer's (askAgainHint).
	if onWinner.isHostExcluded() {
		ls.acceptYield(onWinner.id, time.Duration(req.TTLSeconds)*time.Second)
		return Result{
			State:          "yielded",
			Yielded:        true,
			YieldPriority:  onWinner.priority,
			YieldReason:    refusalKindHostLock,
			LeaseID:        req.Owner,
			DemandWaitSecs: onWinner.demandAge(now),
			RetryAfter:     a.askAgainHint(req.Card),
		}
	}

	// A flip requires live backing (INV-arbiter-4). VRAM was proved above; here
	// the flip must be backed by a live owner PID or an active job id, else the
	// flip is unproven and fences.
	if backed, err := a.flipBacked(req); err != nil || !backed {
		return Result{State: refusalKindHolderUnproven, RetryAfter: retryFlipSecs * time.Second, Refusal: refuse(req, stoppedReason(refusalKindHolderUnproven))}
	}
	return a.applyGrant(ls, req, bounds, onWinner, []string{onWinner.role})
}

// effectiveFloor returns the card's effective VRAM floor (INV-arbiter-6): the
// greater of the card's configured floor and the request's min_vram_mb.
func (a *Arbiter) effectiveFloor(card string, req Request) int {
	floor := a.floorFor(card)
	if req.MinVRAMMB > floor {
		floor = req.MinVRAMMB
	}
	return floor
}

// floorFor returns the exact card's configured VRAM floor (INV-arbiter-6).
func (a *Arbiter) floorFor(card string) int {
	if c, ok := a.reg.Card(card); ok {
		return c.VRAMFloorMB()
	}
	return 0
}

// cooperativeYield accepts a holder's cooperative yield for a strictly more
// urgent requester (INV-arbiter-3).
func (a *Arbiter) cooperativeYield(ls *leaseState, req Request, winner *holder, bounds config.ArbiterBounds) Result {
	// INV-arbiter-11: a waiting owner's demand is durable whether the answer
	// is a refusal or the cooperative yield — the yield waiter is queued
	// demand exactly like the refusals it joins (the holder's renew reports
	// it, the flip mint reads it). Same skip rules as refuse(); a failed
	// write fails closed exactly as refuse() does.
	if !ownInFlightJob(ls, req) {
		if err := a.recordWaitClaim(ls, req); err != nil {
			return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
		}
	}
	ls.acceptYield(winner.id, time.Duration(req.TTLSeconds)*time.Second)
	return Result{
		State:          "yielded",
		Yielded:        true,
		YieldPriority:  winner.priority,
		YieldReason:    refusalKindHigherPriorityWaiter,
		LeaseID:        req.Owner,
		DemandWaitSecs: winner.demandAge(a.now()),
		RetryAfter:     a.askAgainHint(req.Card),
	}
}

// askAgainHint is the retry hint of every answer that leaves a waiting claim
// (a refusal, the cooperative yield): the earliest moment asking again is
// useful. `retry_after_secs` means "do not ask before", so it must fall INSIDE
// the claim's life: the claim stands for the freshness window after the last
// ask (claimFresh) and a requester that still wants the card asks again inside
// it. Until 2026-11-11 the hint WAS the freshness window, so a client that
// obeyed it always arrived after its claim had been purged (the journal of
// 2026-11-10/11: after a `queue_busy` the next ask never came before 300.4 s).
// The hint is the card's managed idle-flip threshold: the earliest moment the
// arbiter's own answer can change for an idle holder, and the number the
// idle-flip yield already hints. It is whole seconds (the wire's unit).
//
// It never reaches past half the claim's life: a requester that obeys it must
// ask again while its claim still stands, as a lease is renewed well inside
// its term. A card whose idle-flip threshold is longer than its claims live
// (the card-2 since 2026-11-28: 3600 s against 300 s) hinted an hour, the
// requester came back to a purged claim and lost its wait age, and the queue
// held its offers to the card for that hour (2026-12-01).
func (a *Arbiter) askAgainHint(card string) time.Duration {
	hint := a.cardManagedIdleFlip(card)
	if life := a.claimFresh(card); life > 0 && hint > life/2 {
		hint = (life / 2).Truncate(time.Second)
	}
	return hint
}

// waitForFlip leaves the claim standing without authorizing another stop.
func (a *Arbiter) waitForFlip(ls *leaseState, req Request, retry time.Duration, why string) Result {
	if err := a.standWaiting(ls, req); err != nil {
		return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
	}
	return Result{State: "busy", RetryAfter: retry, Refusal: refuse(req, why)}
}

// refuse records the requester's waiting demand and returns the named refusal
// bucket requestLease computed (INV-arbiter-2, INV-arbiter-11).
func (a *Arbiter) refuse(ls *leaseState, req Request, bounds config.ArbiterBounds, reason string) Result {
	retry := a.askAgainHint(req.Card)
	if reason == refusalKindHostLock {
		// INV-arbiter-12: the named retry window — wait out the exclusion
		// holder (scaled to the whole-second hint the wire carries).
		retry = retryHostLockSecs * time.Second
	}

	// INV-arbiter-11: a waiting owner's refusal is backed by a durable claim
	// that survives lease release and arbiter restart, retains its wait age,
	// and expires under the refusal-freshness window. Record it (unless this
	// is the card's own holder re-requesting its own in-flight job — a refresh
	// of the lease it already holds, never new waiting demand) so
	// renew/reacquire report the demand's wait age, Claimable reports the
	// cooloff and the host-RAM demand accounting counts the waiting job. The
	// claim is keyed (client, job) exactly like that skip: a DIFFERENT job
	// waiting behind its own owner's lease is real demand and is recorded.
	// A grant consumes the matching claim (see applyGrant); a refresh (a
	// repeat refusal by the same client/job) retargets the claim's wait-start
	// anchor; a withdrawn claim is never resurrected (see store.insertClaim).
	if reason != refusalKindNotReady && !ownInFlightJob(ls, req) {
		if err := a.recordWaitClaim(ls, req); err != nil {
			// Fail closed (failures.md Root 4/11): the claim is NOT durable,
			// so never answer with the transient refusal the caller reads as
			// "your claim is durable". The named refusal reports the failed
			// durable write instead of swallowing it.
			return Result{State: refusalKindOther, Refusal: refuse(req, sprintf("waiting claim not durable: %v", err))}
		}
	}
	return Result{State: reason, RetryAfter: retry, Refusal: refuse(req, refusedByControl(reason))}
}

// recordWaitClaim persists one (client, job) waiting claim for a request that
// did not take the card (INV-arbiter-11) — the durable demand evidence every
// refusal and the cooperative yield share. A failed write is the caller's to
// fail closed on (see refuse).
func (a *Arbiter) recordWaitClaim(ls *leaseState, req Request) error {
	return a.store.insertClaim(req.Card, waitClaim{
		ClaimID:   claimID(req.Owner, req.JobID),
		OwnerID:   req.Owner,
		ClientID:  req.Owner,
		JobID:     req.JobID,
		Unit:      req.Unit,
		Priority:  req.Priority,
		CreatedAt: ls.now,
		WaitStart: ls.now,
		// INV-arbiter-13: the claim keeps the borrower's declared need, so
		// the ledger can weigh it while it waits.
		HostRAMBytes: req.HostRAMBytes,
	})
}

// standWaiting records the waiting claim of a request answered with a wait
// outside refuse() (the flip and its hold), unless it is the holder's own
// in-flight job: the same rule refuse() applies.
func (a *Arbiter) standWaiting(ls *leaseState, req Request) error {
	if ownInFlightJob(ls, req) {
		return nil
	}
	return a.recordWaitClaim(ls, req)
}

// ownInFlightJob reports whether the request is the card's own live holder
// re-requesting its own in-flight job (or no job at all): the lease it already
// holds, not waiting demand (INV-arbiter-11). A request for a DIFFERENT job is
// a new (client, job) borrower whose refusal is real demand.
func ownInFlightJob(ls *leaseState, req Request) bool {
	h := ls.holderFor(req.Owner)
	if h == nil {
		return false
	}
	return req.JobID == "" || req.JobID == h.jobID
}

// applyGrant admits the requester, persisting its row and the holder's outcome,
// reaping the surrendered holder and any dead holders on the card (INV-arbiter-3,
// INV-arbiter-5, INV-arbiter-6, INV-arbiter-9).
func (a *Arbiter) applyGrant(ls *leaseState, req Request, bounds config.ArbiterBounds, winner *holder, stopped []string) Result {
	now := a.now()
	// Item 6: the grant names the rule that
	// governed the handoff that JUST put it on the card, captured BEFORE the
	// batch-leaver mark is cleared below (the clear is part of the grant — the
	// switch is complete). It names a rule only where a warm hold STANDS for
	// this handoff (the journal's "-" is a free card, a VRAM fence, the host
	// lock): release=batch_done (the leaver's release deferred nothing — its
	// last job was batch and its model had no queued work, so the card went to
	// the best waiter at once; the mark is the record even where the flip's
	// pre-clear reaped the released row first); release=interactive_hold (the
	// release-side flip-hold defer stood: an interactive turn's end, the
	// model's next request expected); release=cooloff (the flip cool-off
	// stands for the resident's hot model while this stronger waiter takes the
	// card through it — the window keeps standing for its remainder).
	rule := ""
	if a.batchLeaver[ls.card] != "" {
		rule = "release=batch_done"
	} else if a.flipHoldRemaining(ls.card, now) > 0 {
		rule = "release=interactive_hold"
	} else if !a.coolOffUntil(ls.card, req.Priority, req.Unit == "", now).IsZero() {
		rule = "release=cooloff"
	}
	ttl := boundedTTL(req.TTLSeconds, bounds)
	claimedStart := 0
	// INV-arbiter-1/4: record the live owner identity at grant so a future cycle
	// can re-verify liveness (PID + start-ticks), never a heartbeat alone.
	//
	// A CLAIMED owner pid that does not verify against the kernel is not a live
	// process: granting it would record an unproven identity whose lease is
	// dead-by-liveness on the next cycle (its renewal answers owner_unproven)
	// — authority nobody can hold. Refuse here, under the spec's
	// owner_unproven ("your claimed owner PID is not a live process"), instead
	// of minting a dead lease.
	if req.OwnerPID != 0 {
		st, err := a.liveness.StartTicks(req.OwnerPID)
		if err != nil {
			return Result{State: refusalKindOwnerUnproven, Refusal: refuse(req, "the claimed owner PID is not a live process")}
		}
		claimedStart = int(st)
	}

	h := &holder{
		id: req.Owner,
		// The row's own recorded unit (INV-arbiter-12's row-side
		// classification source): Request.Unit and nothing else.
		role:              req.Unit,
		priority:          req.Priority,
		card:              req.Card,
		phase:             LeasePhaseActive,
		jobID:             req.JobID,
		jobCap:            req.JobCap,
		start:             now,
		expiry:            now.Add(time.Duration(ttl) * time.Second),
		lastHB:            now,
		claimedPID:        req.OwnerPID,
		claimedStartTicks: int64(claimedStart),
		livePID:           req.OwnerPID,
		liveStartTicks:    int64(claimedStart),
		hostExcluded:      a.isExcluded(req.Unit),
		hostRAMBytes:      req.HostRAMBytes,
		flipAnchorTS:      a.inheritedFlipAnchor(ls.card),
		flipHoldUntil:     a.nextFlipHold(ls.card, winner, now),
	}
	// An excluded peer is never left loaded behind its lease: leaving the card
	// always owes the resident's restore, whose swap unloads the peer. A flip
	// already carries that debt; a cold card's grant takes it here.
	if h.flipAnchorTS.IsZero() && a.excludedPeerRuntime(req.Card, req.Unit) != "" {
		h.flipAnchorTS = now
	}
	// The host-RAM lock (INV-arbiter-12) is derived from this row from here
	// on (hostlock.go): an excluded grant is a live exclusion-class lease and
	// holds it; every lease-end path clears it by construction.
	// AA-6 + review 2026-12-11 blocker 4: the
	// grant IS the record — a record that cannot be completed (an identity the
	// registry does not name, or a payload the record's own Validate rejects)
	// is a REFUSAL, never a granted-without-record: the start transaction would
	// have nothing to consume. The record is built and validated ONCE, BEFORE
	// the first handoff mutation below, so a refusal erases NO prior obligation
	// (the restore debt, the batch-leaver mark, the flip anchor and the yielded
	// holder all stand); the refusal carries the underlying validation reason.
	rec, why := a.buildGrantRecord(req, h, winner, stopped)
	if why != "" {
		return Result{State: refusalKindOther, RetryAfter: a.askAgainHint(req.Card),
			Refusal: refuse(req, why)}
	}

	// INV-arbiter-5: when the winner yielded, the grant is a flip (start). Anchor
	// inheritance: the winner of the flip inherits the yielding holder's flip
	// anchor so a loop cannot out-wait the hold (INV-arbiter-5).
	if winner != nil {
		a.noteFlip(ls.card, winner, now)
	}

	// Snapshot the grant's own handoff mutations so a failed persist rolls them
	// back (the atomic-persist case: a refusal erases nothing).
	flipSnap, hadFlip := a.flips[ls.card]
	prSnap, hadPR := a.pendingRestore[ls.card]
	blSnap := a.batchLeaver[ls.card]

	// Reap the surrendered holder and any dead-but-unreaped holder on the card;
	// the successful grant is itself the exact-card drain proof.
	if winner != nil {
		ls.reap(winner.id)
	}
	for id := range ls.dead {
		ls.reap(id)
		_ = a.store.delete(id)
	}
	// A fresh grant supersedes any owed restore for this card: the new flip
	// family owes the resident's restore at its own release (INV-arbiter-5).
	delete(a.pendingRestore, ls.card)
	// THE BATCH-LEAVER MARK (R2): the card's
	// next grant completes its handoff — the warm-hold question now belongs to
	// the new holder, so the previous batch leaver's mark is cleared.
	a.clearBatchLeaver(ls.card)

	ls.add(h)
	// The persona_a boundary grace's anchor (operator 2026-12-13): a fresh grant
	// is a fresh lease — the previous holder's boundary anchor must not survive
	// into this one (one entry per live holder, the same bounded-state shape as
	// idleSince). The new holder's clock starts at its first boundary renewal
	// (renew.go), never here: a grant is not a boundary.
	a.forgetBoundary(h.id)
	if winner != nil {
		a.forgetBoundary(winner.id)
	}
	// The card's keep-warm carry (releasedExternalUntil) is CLEARED at a grant:
	// the card has been taken, so the keep-warm gap it guarded is over. The
	// carry exists to keep a LOWER band from stealing the card in the gap after
	// a release; once the card is granted to anyone (the batch's next job, a
	// stronger requester, the resident's own work), that gap has closed. Without
	// this clear the carry would outlive its purpose and hold a weaker requester
	// past the window the batch's own next job already used (operator 2026-12-14,
	// the rank ruling).
	delete(a.releasedExternalUntil, ls.card)
	delete(a.releasedExternalBand, ls.card)
	// The P0 root lane's keep-warm hold (rootLaneHoldUntil) is CLEARED at a
	// grant too (operator 2026-12-14): the operator's follow-up taking the card
	// IS the early end of the hold — the window exists to keep the card warm for
	// HIS follow-up, and once the card is granted the hold has served its purpose
	// (or was superseded by a new occupant). Same clear-site discipline as the
	// carry above: no entry outlives the grant it guarded.
	delete(a.rootLaneHoldUntil, ls.card)
	if err := a.store.insert(h, req.Card); err != nil {
		// The persist failed: roll back the grant's OWN handoff mutations so the
		// refusal erases nothing. The dead-holder store deletes above are an
		// independent, proven cleanup (INV-arbiter-8) and are NOT rolled back.
		if hadFlip {
			a.flips[ls.card] = flipSnap
		} else {
			delete(a.flips, ls.card)
		}
		if hadPR {
			a.pendingRestore[ls.card] = prSnap
		} else {
			delete(a.pendingRestore, ls.card)
		}
		if blSnap != "" {
			a.batchLeaver[ls.card] = blSnap
		} else {
			delete(a.batchLeaver, ls.card)
		}
		if winner != nil {
			// The inverse of ls.reap(winner.id): the surrendered holder is
			// live on the card again (leaseState carries no reaped flag —
			// reap deletes from both sets, so re-adding restores membership).
			ls.add(winner)
		}
		delete(ls.live, h.id)
		return Result{State: refusalKindOther, RetryAfter: a.askAgainHint(req.Card),
			Refusal: refuse(req, sprintf("store write failed: %v", err))}
	}
	// once the runtime is gone (heldcards.go).
	a.noteHeldRestores(req.Unit, req.Owner, now)
	// ROW L52: the granted unit's stop is spent (the unit is loaded again under
	// this grant), so its stop record is dropped — bounded state, no entry
	// outlives the moment it described (stoprecord.go).
	a.clearStoppedUnit(req.Card, req.Unit)
	// The flip cool-off's hot-model evidence: a grant for the resident's own
	// unit is model demand (helpers.go cardFlipCooloff). The INTERACTIVITY gate
	// — only an INTERACTIVE turn (a coder/
	// session job, the managedGrace default: unknown is batch) arms the
	// cool-off; a batch job earns no warm hold, so its grant notes no
	// hot-model evidence and the card goes to the best waiter at its job
	// boundary.
	if a.managedGrace(req.JobID) {
		a.noteResidentActivity(req.Card, req.Unit, req.JobID, req.Priority, now)
	}
	// THE BATCH MORE HINT: keep the LATEST
	// more per (card, model) — the job's hint supersedes the earlier one for
	// the model it ran on (the lane model key, the same key the flip cool-off
	// and the more-gap hold use). The release side reads it: a more:true
	// release arms the model's gap hold, a non-more release clears it.
	if a.batchMoreReq == nil {
		a.batchMoreReq = map[string]map[string]bool{}
	}
	if a.batchMoreReq[req.Card] == nil {
		a.batchMoreReq[req.Card] = map[string]bool{}
	}
	if lane := a.laneUnit(req.Card, req.Unit); lane != "" {
		a.batchMoreReq[req.Card][lane] = req.moreHint()
	}
	// A durable grant supersedes every other model's gap, even when its
	// released holder has already been reaped and winner is nil.
	for oldLane := range a.batchMore[req.Card] {
		if oldLane != a.laneUnit(req.Card, req.Unit) {
			a.clearBatchMore(req.Card, oldLane)
		}
	}
	// INV-arbiter-11: a grant consumes the waiting claim this owner was holding
	// (matching client/job); a live PID alone cannot keep a withdrawn claim
	// alive, and a grant supersedes any wait.
	_ = a.store.deleteClaim(req.Card, claimID(req.Owner, req.JobID))
	res := Result{
		State:        "granted",
		LeaseID:      req.Owner,
		TTLSeconds:   ttl,
		StoppedUnits: stopped,
		// Item 6: the regime the handoff was decided under (captured at the
		// top of the grant, before the batch-leaver mark is cleared).
		Rule: rule,
	}
	// The arbiter's runtime decision record (INV-arbiter-4/5): the SAME
	// validated record built before the handoff mutations — a grant is never
	// answered granted-without-record, and the record the caller consumes is
	// the one whose identity and payload the registry already completed.
	res.Grant = rec
	switch {
	case a.excludedPeerRuntime(req.Card, req.Unit) != "":
		// A host-RAM-excluded peer's start consumes a record naming IT
		// (INV-execution-6, docs/contracts/arbiter.md "Runtime decision record"):
		// the flip's retry is the switch that stops the resident and starts the
		// peer, a cold card is its plain start. The resident is not loaded either
		// way, so its flip window never arms here.
		a.disarmResident(req.Card)
	case winner != nil:
		a.armResident(req.Card)
	case len(stopped) > 0:
		a.disarmResident(req.Card)
	default:
		a.armResident(req.Card)
	}
	return res
}

// buildGrantRecord builds and validates the grant's runtime decision record
// ONCE, before any handoff mutation (review 2026-12-11 blocker 4). It
// mirrors the grant's record switch (excluded peer / flip over a winner /
// resident flip family / plain start): the record's decision and runtime
// identity are the same the switch below publishes, and the admitted RAM
// figure is stamped on a start/switch before the record's own Validate runs
// again (a stamped figure must still pass; Validate rejects positive RAM on a
// stop, so stamping applies to start/switch only). It returns (rec, "") when
// the record is minted, else (nil, why) with the underlying reason carried —
// the refusal the grant answers, erasing nothing.
func (a *Arbiter) buildGrantRecord(req Request, h *holder, winner *holder, stopped []string) (*wire.RuntimeGrant, string) {
	var rec *wire.RuntimeGrant
	var why string
	if excludedPeer := a.excludedPeerRuntime(req.Card, req.Unit); excludedPeer != "" {
		kind := wire.RuntimeDecisionStart
		if len(stopped) > 0 {
			kind = wire.RuntimeDecisionSwitch
		}
		rec, why = a.runtimeRecord(req.Card, excludedPeer, kind, req.Owner, req.JobID, h.expiry, stopped)
	} else if winner != nil {
		// The switch's record names the runtime being started — the
		// requester's lane — never the resident by reflex.
		rec, why = a.runtimeGrant(req.Card, a.laneUnit(req.Card, req.Unit), wire.RuntimeDecisionSwitch, req.Owner, req.JobID, h.expiry, stopped)
	} else if len(stopped) > 0 {
		// The resident flip (grant.go's turn-taking): one family whose
		// decision stops the surrendered runtime — a stop names the runtime
		// that holds the card and carries no stopped_units (the wire
		// grammar); the Result keeps the stopped list for the release-side
		// restore. The name is the surrendering runtime, else the loaded
		// runtime, else the configured resident (the same precedence the
		// flip's stop target takes).
		stopTarget := ""
		if len(stopped) > 0 {
			stopTarget = stopped[0]
		}
		if stopTarget == "" {
			stopTarget = a.loadedRuntimeKey(req.Card)
		}
		rec, why = a.runtimeGrant(req.Card, stopTarget, wire.RuntimeDecisionStop, req.Owner, req.JobID, h.expiry, nil)
	} else {
		// A plain start names the runtime the grant lands on — the
		// requester's lane — never the resident by reflex (the 2026-12-10
		// class: a record naming the resident while a peer's lane was granted
		// started nothing the start transaction could consume).
		rec, why = a.runtimeGrant(req.Card, a.laneUnit(req.Card, req.Unit), wire.RuntimeDecisionStart, req.Owner, req.JobID, h.expiry, nil)
	}
	if rec == nil {
		return nil, why
	}
	if rec.Decision != wire.RuntimeDecisionStop {
		// INV-arbiter-13: the start/switch ticket carries what the ledger
		// admitted; the stamped figure must still pass the record's own
		// Validate (a stop carries no positive RAM).
		rec.HostRAMBytes = req.admittedRAM
		if err := rec.Validate(); err != nil {
			return nil, sprintf("runtime_record_invalid: %s", err)
		}
	} else {
		// ROW L52: a grant family that stops the surrendered runtime records
		// the arbiter's OWN stop of that unit (stoprecord.go), so the
		// job-terminal seam releases the stopped unit's lease at the stop.
		a.noteStoppedUnit(req.Card, rec.Runtime, rec.GrantID, rec.JobID, a.now())
	}
	return rec, ""
}

// inheritedFlipAnchor records the flip anchor a grant over an UN-RESTORED card
// inherits (INV-arbiter-5: "a re-grant over an un-restored card inherits the
// original flip anchor so a loop cannot out-wait the hold"): the row carries
// the anchor TIME so every later release-side restore-or-defer decision runs
// from the ORIGINAL flip, not from each re-grant. Zero when no anchor is
// inherited (the release decision then falls back to the lease start — the
// the original's flip_ts-or-acquired_ts rule).
func (a *Arbiter) inheritedFlipAnchor(card string) time.Time {
	ft := a.flips[card]
	if ft == nil || ft.anchorTS.IsZero() || a.residentActive(card) {
		return time.Time{}
	}
	return ft.anchorTS
}

// nextFlipHold computes the flip-hold window for a new grant (INV-arbiter-5). A
// grant over a yielding holder inherits the anchor (anchor inheritance): the hold
// runs from the oldest live anchor in the chain. A grant over an UN-RESTORED
// card inherits the original flip anchor too ("a re-grant over an un-restored
// card inherits the original flip anchor so a loop cannot out-wait the hold" —
// the flip family's own grant and every borrower-loop re-grant) — the
// un-restored test is the resident's liveness: loaded = restored. A grant over
// a restored/empty card starts no hold; a release whose holder is provably dead
// clears it.
func (a *Arbiter) nextFlipHold(card string, winner *holder, now time.Time) time.Time {
	// THE NO-GRACE RULE (operator 2026-10-31): an EXTERNAL (unit-less) holder
	// gets NO flip-hold grace against same-priority work — it finishes its
	// job and yields at the boundary. A MANAGED holder (the coder lane) keeps
	// the full hold window (the canary's grace is the law's point).

	// Operator ruling 2026-10-30 (defect: residency churn starving renders):
	// a placement/re-placement must NOT mint a fresh multi-minute flip-hold
	// while queued render demand is already waiting on the card. The hold is
	// an anti-flap barrier for a real flip against idle cards only — "no GPU
	// idle while work is queued". Waiting work that IS the demand pressure
	// (demandPressure: any non-withdrawn waiting claim) suppresses the mint.
	ft := a.flips[card]
	if winner == nil {
		// The PLACEMENT rule (operator 2026-10-30): a placement/re-grant over
		// an un-restored card mints the anti-flap hold only when NOTHING waits
		// — ANY queued demand (renders included) suppresses it ("no GPU idle
		// while work is queued").
		if a.demandPressure(card, now) {
			return time.Time{}
		}
		if ft != nil && !ft.anchorTS.IsZero() && !a.residentActive(card) {
			return ft.anchorTS.Add(time.Duration(a.cardFlipHold(card)) * time.Second)
		}
		if ft != nil {
			ft.reset()
		}
		return time.Time{}
	}
	// THE GRACE RULE (operator 2026-10-31): an EXTERNAL (unit-less) holder
	// gets NO grace — it finishes its job and yields to same-prio at the
	// boundary. A MANAGED holder (the coder lane) keeps its grace: external-
	// only demand never cancels it ("But coder keeps grace"), while queued
	// MANAGED work still does ("no GPU idle while work is queued").
	if winner != nil && winner.role == "" {
		return time.Time{}
	}
	if a.managedDemandPressure(card, now) {
		return time.Time{}
	}
	// A flip (over a yielded holder) inherits the anchor; the hold re-arms from
	// the anchor time.
	if ft == nil {
		ft = newFlipTracker(winner.id, winner.start, a.cardFlipHold(card))
		a.flips[card] = ft
	}
	ft.noteYield(winner.id, winner.id, winner.start)
	_, anchorTS, _ := ft.anchor()
	if anchorTS.IsZero() {
		anchorTS = now
	}
	return anchorTS.Add(time.Duration(a.cardFlipHold(card)) * time.Second)
}

// noteFlip records the flip anchor (INV-arbiter-5). See nextFlipHold for the
// anchor-inheritance contract.
func (a *Arbiter) noteFlip(card string, winner *holder, now time.Time) {
	ft := a.flips[card]
	if ft == nil {
		ft = newFlipTracker(winner.id, winner.start, a.cardFlipHold(card))
		a.flips[card] = ft
	}
	ft.noteYield(winner.id, winner.id, winner.start)
}

// managedHolderIdle reports whether a managed holder is NOT in an active job
// (its warm-join park — the idle-flip rule's predicate). The G2 activity
// clock is the source: work activity (renewals naming the backed job) clears
// the anchor; the park's empty-job renewals let it run.
func (a *Arbiter) managedHolderIdle(h *holder, now time.Time) bool {
	t, ok := a.idleSince[h.id]
	return ok && now.Sub(t) >= a.cardManagedIdleFlip(h.card)
}

// defaultAbandonedIdleSecs is the G2 abandoned-idle fence's ABSENT-CONFIG
// default (the original source)'s ABANDONED_IDLE_SECS; the scheduling study's
// recommendation table row 10: KEEP 420 s and port it): a live-process holder
// with no backed GPU work for this long is abandoned — the reap bounds the
// dead time from the lease TTL (up to 1800 s) to 420 s. The value moved to
// config/cards.json `abandoned_idle_secs` (2026-11-01, behavior-identical:
// both cards carry 420); this constant is what an absent or non-positive field
// falls back to (helpers.go cardAbandonedIdle).
const defaultAbandonedIdleSecs = 420 * time.Second

// noteWorkActivity records observed backed GPU work for a holder (the
// renew/acquire naming its in-flight job — the slot actor's activity clock
// reaching the arbiter over the lease wire, LeaseRenew.active_job_id). Work
// clears the abandoned-idle countdown (the original's
// `lease.pop("idle_since")` on activity).
func (a *Arbiter) noteWorkActivity(owner string) {
	// G2's activity CLASSING (2026-10-31, "no grace period for persona_a"): a
	// unit-less EXTERNAL row (persona_a's gpuctl window-hold class) gains its
	// activity ONLY from real GPU work processes (abandonedIdleFor's probe —
	// the original's gpu_blocking_procs legacy branch). A renewal naming a
	// (often finished) job id is never activity for it. Managed runtime rows
	// (the original's mg3-q6/q4 class) keep the claim-backed activity
	// clock over the lease wire.
	// An unreadable row is not observed work: the idle clock stays as it is
	// (it used to be cleared, so a store error put off the abandoned-idle
	// reap).
	row, ok, err := a.store.ownerState(owner)
	if err != nil || (ok && row.role == "") {
		return
	}
	delete(a.idleSince, owner)
}

// noteBoundary records the holder's JOB BOUNDARY moment (the persona_a boundary
// grace's anchor, operator 2026-12-13): the renewal that names no job or a
// NEW job ends the previous job — the boundary — and the persona_a hand's clock
// runs from here (llmbatch.go managedBoundaryDemand). A renewal naming the
// SAME in-flight job is a mid-job heartbeat and never calls this: it CLEARS
// the anchor instead (renew.go) — the job is running, not the boundary. The
// entry is deleted when the holder's lease ends (release/reap/grant) so one
// entry stands per live holder.
func (a *Arbiter) noteBoundary(owner string, now time.Time) {
	if a.boundarySince == nil {
		a.boundarySince = map[string]time.Time{}
	}
	a.boundarySince[owner] = now
}

// forgetBoundary drops the holder's boundary anchor: its lease ended (the
// release/reap/grant paths). One entry per live holder — the same bounded-
// state shape as idleSince's deletion at reap.
func (a *Arbiter) forgetBoundary(owner string) {
	delete(a.boundarySince, owner)
}

// SetBlockingProcsProbe wires the GPU-work-process probe (wiring.go's
// nvidia-smi compute-apps provider). nil keeps the legacy claim-only behavior.
func (a *Arbiter) SetBlockingProcsProbe(fn func(card string) (int, error)) {
	a.blockingProcs = fn
}

// abandonedIdleFor is the G2 abandoned-idle rule per holder CLASS. An
// EXTERNAL/unit-less holder (persona_a's window-hold class) follows the
// original's legacy branch exactly: real GPU work
// gpu_blocking_procs, non-exempt/non-backend — is the ONLY activity. A
// heartbeat or a named (often finished) job id is not activity; the operator's
// law is "no grace period for persona_a": the hold is real only while the GPU
// works, and 420s of a dark card reaps it. Managed runtime holders keep the
// claim-backed activity rules (their resident backend is exempt from the
// process count by design — the original's mg3-q6/q4 branch).
func (a *Arbiter) abandonedIdleFor(h *holder, now time.Time) bool {
	if h.role == "" && a.blockingProcs != nil {
		// A6: the card's process count is the hold's picture, asked once per
		// card (the reap scan walks every holder; a card with several dead
		// external holders forksed nvidia-smi once per holder).
		n, err := a.hostMemo.askProcs(h.card, func() (int, error) { return a.blockingProcs(h.card) })
		if err != nil {
			return false // unobservable: never reap blind (the original)
		}
		if n > 0 {
			delete(a.idleSince, h.id) // observed GPU work: clear the countdown
			return false
		}
	}
	return a.abandonedIdle(h.id, h.card, now)
}

// abandonedIdle reports the G2 abandoned-idle rule for one holder (the
// original's _abandoned legacy branch exactly): the FIRST idle observation
// anchors the countdown (never reap blind); later idle observations advance
// it; observed work clears it (noteWorkActivity). True once the holder has
// been idle for the card's abandoned-idle fence (helpers.go cardAbandonedIdle
// — config data with the 420s compiled default).
func (a *Arbiter) abandonedIdle(owner, card string, now time.Time) bool {
	if a.idleSince == nil {
		a.idleSince = map[string]time.Time{}
	}
	t, ok := a.idleSince[owner]
	if !ok {
		a.idleSince[owner] = now
		return false
	}
	return now.Sub(t) >= a.cardAbandonedIdle(card)
}

// reapDead removes provably dead holders once the card's VRAM is observable
// (INV-arbiter-8). A dead holder on a card whose VRAM cannot be read stays
// recorded as a fence: its slot is
// not freed for a more-urgent waiter, and the lease state is not deleted.
func (a *Arbiter) reapDead(ls *leaseState, checker *livenessChecker, bounds config.ArbiterBounds) {
	now := a.now()
	for _, h := range ls.dead {
		// A released row outside its hold is finished work — reap-able
		// outright; an EXPIRED row is dead by the TTL's first-class death
		// criterion (types.go holdsNow: "a service-owned row whose job ended
		// must never outlive it" — the original's reap() _expired branch); an
		// ABANDONED row (G2: live process, no backed work for 420s) is the
		// the original's _abandoned class; and an active row needs the provably-dead
		// identity proof. The periodic sweep (sweep.go) runs this same rule
		// with zero traffic, so an expired or abandoned row can never outlive
		// a sweep interval.
		aband := a.abandonedIdleFor(h, now)
		dead := h.released || h.expired(now) || a.isDead(checker, h, now, bounds) || aband
		if dead {
			fence := a.vramFence(ls.card, now)
			a.noteVRAMFence(ls.card, h.id, "reap_fenced", fence)
			if fence == nil {
				// The reap owes the resident's restore (test_abandoned_lease:
				// "whatever it stopped is owed a restore — recorded as a
				// deferred restore").
				a.notePendingRestore(ls.card, h.id, h.flipAnchorTS)
				delete(a.idleSince, h.id) // the countdown's subject is gone
				a.forgetBoundary(h.id)    // the boundary anchor's subject is gone
				a.leaseEvent(ls.card, h, "reap", sprintf("dead released=%v expired=%v abandoned=%v", h.released, h.expired(now), aband), "", "INV-arbiter-8")
				ls.reap(h.id)
				_ = a.store.delete(h.id)
				a.noteHoldEnded(ls.card)
				continue
			}
		}
	}
}

// isDead reports whether a holder is provably dead (INV-arbiter-8): recorded
// owner identity no longer matches the live process (a live heartbeat alone is
// never liveness — INV-arbiter-1), or its heartbeat is stale past the bound.
func (a *Arbiter) isDead(checker *livenessChecker, h *holder, now time.Time, bounds config.ArbiterBounds) bool {
	return h.isDead(checker, now, bounds.HeartbeatTimeout)
}

// probeVRAM reports exact-card free VRAM at now, or an error when the probe
// cannot take the measurement (INV-arbiter-6: unreadable is unproven, never a
// fabricated zero).
func (a *Arbiter) probeVRAM(card string, floor int, now time.Time) (int, error) {
	if a.vram == nil {
		return 0, errVRAMUnproven // INV-arbiter-6: nil probe is unproven (fenced).
	}
	return a.vramFreeMB(card, now)
}

// vramFreeMB is the card's VRAM reading from the hold's picture (A6: one
// reading per card per lock hold; the flip's post-teardown re-proof is a
// LATER hold and asks freshly, as the old code did). The reading is live at
// call time, so the memo only removes duplicate forks of the same moment.
func (a *Arbiter) vramFreeMB(card string, now time.Time) (int, error) {
	return a.hostMemo.askVram(card, now, a.vram.FreeMB)
}

// vramObservable reports that the card's exact-card VRAM probe answers with a
// real reading, which is all a reap waits for (INV-arbiter-8). It is not a
// drain proof at a floor and was misnamed one (`drainProven` with floor 0,
// until 2026-11-12): the next grant re-proves the card's floor (INV-arbiter-6)
// and a restore proves it (INV-arbiter-5, restore.go). A floor here would fence
// a card whose resident is still loaded after a managed holder died, until
// manual recovery; a zero-GPU-process test would fence it for good behind an
// idle warm Comfy (CO-12, parent ruling: say what it does).
func (a *Arbiter) vramObservable(card string, now time.Time) bool {
	return a.vramFence(card, now) == nil
}

// vramFence is why the card's VRAM is not observable (INV-arbiter-6/8): no
// probe, an unreadable probe (its own error) or a negative reading; nil when
// the reading is real.
func (a *Arbiter) vramFence(card string, now time.Time) error {
	if a.vram == nil {
		return errVRAMUnproven // INV-arbiter-6/8: no probe, unobservable, fenced.
	}
	free, err := a.vramFreeMB(card, now)
	if err == nil && free < 0 {
		return fmt.Errorf("negative free VRAM reading %d MB", free)
	}
	return err
}

// flipBacked reports whether the request carries live backing for a flip
// (INV-arbiter-4): a live owner PID (verified against start-ticks) or a
// non-empty active job id.
