package slot

import (
	"context"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// stepOffer admits one job (INV-execution-1, INV-execution-7): a serial slot
// answers a second offer busy while running or quiescing — never silently
// drops it — and admits a job only on its own entry (INV-queue-15 targeting),
// with the runtime INV-execution-8 selects (the chain-entry clause or the
// persona binding), after a positive readiness probe (INV-execution-5/9), and
// with its lease (or as a remote slot). The admitted job is run through the
// client; its result flows back through a completeEvent.
func (a *Actor) stepOffer(st *state, ev offerEvent) {
	// A re-offer of a job this entry is ALREADY RUNNING (the serial floor's
	// single run, or a member of a concurrent slot's run set) is answered
	// ACCEPTED, idempotently (2026-10-30, the restart-desync fix): a control
	// restart loses its in-memory pending-offer bookkeeping, so the accepted
	// ack of an in-flight offer falls on the floor and the queue — whose
	// durable row is still queued — re-offers forever while the job runs
	// anyway. Re-acking accepted resyncs the row on the spot; the queue
	// marks it running and the churn ends (INV-execution-1: an offer is
	// never silently dropped, and a duplicate offer joins its existing run).
	//
	// This holds EVEN WHILE the slot is quiescing for a peer's open boundary
	// (2026-12-05 review, finding 2): a duplicate offer for a run-set member
	// whose peer's receipt is retrying must be answered accepted, never busy —
	// a busy answer makes router.offerAck delete the job's routing record, and
	// the run's cancel could then no longer route (the run is still admitted).
	if ev.jobID != "" && a.isRunning(st, ev.jobID) {
		a.emitAck(ev.ack(wire.OfferOutcomeAccepted))
		return
	}
	if st.phase == PhaseQuiescing {
		// The job boundary is open (quiescing): a queued offer waits until it
		// closes (INV-execution-1/4). This holds for the serial floor AND a
		// concurrent slot alike — a boundary proves quiescence before the next
		// admission, so no second generation is admitted across an open
		// boundary.
		a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
		a.emitAck(ev.ack(wire.OfferOutcomeBusy))
		return
	}
	// Entry targeting (INV-queue-15): the job runs on the entry the offer
	// targets, or it is answered here and not run. A targeted offer this
	// actor cannot confirm as its own is refused: a re-offer to this actor
	// can never serve another entry. An un-targeted (legacy) offer is an
	// execution-side entry choice and this actor may take it.
	if ev.entry != "" && ev.entry != a.entry {
		a.dispatchDied(st, ev.jobID, PhaseActivityRefusal)
		a.emitAck(ev.ack(wire.OfferOutcomeRefused))
		return
	}
	// Model selection (INV-execution-8): one decision, two clauses (the rule
	// is documented in execution.go's package doc).
	//
	//  CHAIN-ENTRY CLAUSE: a chain-targeted offer (the queue dispatched it to
	//  this named entry, INV-queue-15) at an entry that DECLARES the runtime
	//  it serves runs the job's function on the entry's declared REGISTERED
	//  runtime — the persona's model binding governs LOCAL card selection
	//  only. The declaration is never guessed: an entry whose declared
	//  runtime is unknown or unregistered — or whose client serves another
	//  runtime than the entry declares — is refused BY NAME (a re-offer can
	//  never fix a declaration).
	//
	//  PERSONA-BINDING SELECTION (a local card entry, and an un-targeted
	//  legacy offer): the runtime key the job's PERSONA BINDING requires —
	//  never a caller model name. An unresolvable binding refuses (never
	//  defaulted); a binding this slot cannot serve right now is busy (loading
	//  it is the lifecycle's/arbiter's decision, not this actor's).
	//
	//  PIN CLAUSE (INV-config-12 `card@model`): a chain-targeted offer whose
	//  persona pins a runtime on that entry requires the PIN instead of the
	//  binding — on a local card it is the swap target exactly like a
	//  persona bound to that model; on a declaring entry a pin other than
	//  the declared runtime is refused by name (never served by another).
	//
	//  SERVED-IDENTITY CLAUSE (servedidentity.go, 2026-11-25): on an entry
	//  whose served runtime is observed (a remote slot), the job's stated
	//  identity — named model, else pin, else a binding the entry can serve —
	//  must be the one the admission probe observes serving; the observed
	//  identity, never the declared anchor, is the run's identity.
	runtimeKey, ok := a.selector.Select(ev.persona, ev.capability)
	if !ok {
		a.dispatchDied(st, ev.jobID, PhaseActivityRefusal)
		a.emitAck(ev.ack(wire.OfferOutcomeRefused))
		return
	}
	pin, pinned := entryPin(a.selector, ev.persona, ev.entry)
	if pinned {
		runtimeKey = pin
	}
	si, observedIdentity := a.client.(ServedIdentity)
	if observedIdentity {
		want, refuse := identityWant(si, ev.namedModel, runtimeKey, pinned)
		if refuse {
			a.dispatchDied(st, ev.jobID, PhaseActivityRefusal)
			a.emitAck(ev.ack(wire.OfferOutcomeRefused))
			return
		}
		ev.wantIdentity = want
	}
	entryServes := false
	servedRuntime := runtimeKey
	if ev.entry != "" {
		if declared, declares, registered := chainEntryRuntime(a.selector, ev.entry); declares {
			// the pin is held against the declaration only where the
			// declaration is the served identity; a ServedIdentity entry held
			// it against the observed identity above.
			pinMiss := pinned && pin != declared && !observedIdentity
			if !registered || declared != a.client.Key() || pinMiss {
				a.dispatchDied(st, ev.jobID, PhaseActivityRefusal)
				a.emitAck(ev.ack(wire.OfferOutcomeRefused))
				return
			}
			entryServes = true
			servedRuntime = declared
		}
	}
	if !entryServes && !servesRuntime(a.client, runtimeKey) {
		a.dispatchDied(st, ev.jobID, PhaseActivityBusyUnservable)
		a.emitAck(ev.ack(wire.OfferOutcomeBusy))
		return
	}
	// a no-pin selection on a non-declaring entry runs the client's own key
	// (the empty-runtime fallback at run construction): whatever the device
	// holds serves it — never a swap, never a wait on a runtime nobody holds.
	if runtimeKey == RuntimeNoPin && !entryServes {
		servedRuntime = ""
	}
	ev.runtime = servedRuntime
	// INV-execution-1 as amended: a card admits up to its resident model's
	// declared max_concurrent_jobs concurrent generations. A serial slot
	// (capacity 1) answers a second offer busy while it runs or quiesces —
	// exactly the old behavior. A concurrent slot (capacity > 1) admits the
	// offer while it is under capacity. The capacity is read from the job's
	// RESOLVED runtime (the model that will actually serve it), so the gate is
	// exact: a job for a concurrent runtime may share the card, a job for a
	// serial runtime never does.
	if st.phase == PhaseRunning && st.runCount() >= a.capacityFor(ev.runtime) {
		a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
		a.emitAck(ev.ack(wire.OfferOutcomeBusy))
		return
	}
	// A concurrent slot already running: the second generation SHARES the
	// held lease and the loaded model (one card, one weight set, N independent
	// sessions — the engine's own continuous batching). It skips the park /
	// lease-turn / fresh-acquire machinery of a first admission (that logic
	// assumes a single running job and a lease that may need to turn), and
	// joins the existing run set directly — but ONLY when it runs the SAME
	// runtime the slot is already serving: a join never swaps the loaded model
	// under a running generation (exactly one runtime is loaded at a time; the
	// lifecycle's swap transaction is the first admission's decision, never a
	// join's). A different-runtime offer answers busy (the queue re-offers when
	// the slot drains and the swap can run).
	//
	// A join is authorized against a LIVE lease at the admitted priority
	// (2026-12-05 review, finding 3): the join rides the held lease, so the
	// lease must still be held (a renewal that reported Held=false means the
	// arbiter took the card — the join is refused busy, never admitted onto a
	// lease the actor knows is gone) and the arbiter's armed yield (INV-
	// execution-20) must not stand (a yielded lease releases at its next
	// boundary; fresh work does not prolong it). A lower-priority job never
	// rides a lease admitted at a higher priority (INV-queue-4: the arbiter
	// weighs a lease at its admitted priority).
	if st.phase == PhaseRunning && st.runCount() > 0 {
		if !a.sameRuntime(st.leaseRuntime, ev.runtime) {
			a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
			a.emitAck(ev.ack(wire.OfferOutcomeBusy))
			return
		}
		if a.lease != nil && st.leaseAcquired {
			if st.leaseExpired {
				// The actor has observed the lease gone (a renewal answered
				// Held=false): a join is refused busy, never admitted onto a
				// lease the actor knows is gone.
				a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
				a.emitAck(ev.ack(wire.OfferOutcomeBusy))
				return
			}
			if st.yieldArmed {
				// The arbiter armed a cooperative yield (INV-execution-20):
				// the held lease releases at its next boundary and fresh work
				// does not prolong a yielded lease.
				a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
				a.emitAck(ev.ack(wire.OfferOutcomeBusy))
				return
			}
			// THE SAME-MODEL FREE-SLOT BYPASS (operator 2026-12-05/06, the
			// documented ABC rule: "C can bypass B as long as A prio1 same
			// model"). A weaker band may ride a held P1 lease in a free engine
			// slot. The anchor is the held lease's admitted priority being 1;
			// the same-model and free-slot conditions are ALREADY proven by the
			// gates above this one (the capacity gate at the top of the join
			// path, the sameRuntime gate), so this is model-based, NOT
			// capability-based — coders and chat alike. A weaker band still
			// never rides a NON-P1 grant: every other mixed-band direction
			// waits for its own grant (INV-queue-4: the arbiter weighs a lease
			// at its admitted priority; a P5 job must not run on a P1 grant and
			// a P1 job must not join a P5 grant). Same-band work joins.
			if ev.priority != st.leasePriority && !p1AnchorHeld(st) {
				a.dispatchDied(st, ev.jobID, PhaseActivityBusyRunning)
				a.emitAck(ev.ack(wire.OfferOutcomeBusy))
				return
			}
		}
		a.joinConcurrent(st, &ev)
		return
	}
	a.admitOffer(st, &ev)
}

// capacityFor resolves how many concurrent generations the job's runtime
// admits on this card (INV-execution-1 as amended). nil seam or any answer
// <= 1 reads the serial floor (capacity 1): the actor admits exactly one
// generation. This is the one reader of the Capacity seam; a model that
// declares none keeps the serial behavior exactly.
func (a *Actor) capacityFor(runtimeKey string) int {
	if a.capacity == nil {
		return 1
	}
	if cap := a.capacity(runtimeKey); cap > 1 {
		return cap
	}
	return 1
}

// isRunning reports whether jobID is one of the slot's admitted generations
// (the serial floor's single run, or one of a concurrent slot's run set).
func (a *Actor) isRunning(st *state, jobID string) bool {
	if jobID == "" {
		return false
	}
	if st.runningJobID == jobID {
		return true
	}
	for _, r := range st.running {
		if r.jobID == jobID {
			return true
		}
	}
	return false
}

// joinConcurrent admits a second (or Nth) generation onto a concurrent slot
// that is already running: it shares the held lease and the loaded model and
// is added to the run set without the park/lease-turn machinery of a first
// admission. The run is started through the same startConcurrent path.
func (a *Actor) joinConcurrent(st *state, ev *offerEvent) {
	a.startConcurrent(st, ev)
}

// parkHoldsAgainst reports whether the park's policy holds (busy_park,
// busy_grace) stand against the offer. INV-queue-7 bounds every policy hold
// by the band wait window, so a job the queue offers as starved passes them:
// the queue's own sole-P1 KV hold (residency_deferred) releases at the same
// bound, and the slot keeps the queue's rule, not a stricter one. The job
// still asks the arbiter (the join's renewal or its own acquire), CO-60, and
// a running generation is never interrupted.
func (st *state) parkHoldsAgainst(ev *offerEvent) bool {
	return !ev.starved
}

// servesRuntime reports whether the entry's client can serve runtimeKey —
// the INV-execution-8 persona-binding clause's eligibility: a RuntimeSet
// client answers for its whole configured serve set (a card's resident plus
// its swappable peers — the retired swappable_peer_units law), any other
// client serves exactly its own Key(). A binding outside the set is busy
// (what the card loads is the lifecycle's swap decision, not this actor's).
func servesRuntime(c ExecutionClient, runtimeKey string) bool {
	if rs, ok := c.(RuntimeSet); ok {
		return rs.Serves(runtimeKey)
	}
	return runtimeKey == c.Key()
}

// observeReadiness is the typed readiness observation of the client
// (INV-execution-16): the ReadinessObserver capability when the client has
// one, else the legacy bool mapped to ready/not-ready (a legacy client cannot
// report a pending observation).
func (a *Actor) observeReadiness(ctx context.Context) ReadinessState {
	if observer, ok := a.client.(ReadinessObserver); ok {
		return observer.ObserveReadiness(ctx)
	}
	if a.client.Readiness(ctx) {
		return ReadinessReady
	}
	return ReadinessNotReady
}

// admitOffer runs the admission of one offer: the lease acquire (a local
// card) FIRST — the arbiter's INV-arbiter-6 gate proves exact-card free VRAM
// at the floor BEFORE the card is loaded, so a backend must never start
// before the card is granted (the load-before-lease order fenced the entry:
// its own resident filled the VRAM the grant requires free) — then the typed
// readiness observation (whose materialization is the cold-start trigger,
// now under the granted lease), then the run.
func (a *Actor) admitOffer(st *state, ev *offerEvent) {
	// The admitted job's own attributes (G3's warm window sizes from the
	// persona's idle_hold_secs; the warm join compares priorities).
	st.jobPersona, st.jobPriority, st.jobRuntime = ev.persona, ev.priority, ev.runtime
	if a.lease != nil && st.leaseAcquired && !st.parkUntil.IsZero() {
		// G3's warm-batch admission (the warm window IS the parked lease):
		// follow-up work JOINS the held lease — "Same-priority work shares
		// the incumbent runtime instead of displacing it. More urgent work
		// may enter...; lower-priority work waits for this bounded hold to
		// end" (_slot_actor.py:453-455) — never a per-job
		// acquire/start/release cycle. A lapsed window releases the quiet
		// card to elastic work before the fresh acquire below.
		if a.now().Before(st.parkUntil) {
			// Weaker work waits the hold out ONLY when it would displace the
			// parked runtime; on the same runtime it joins (operator R4: the
			// park protects the loaded model, not the card — a same-model
			// job's KV comes back from RAM in seconds).
			if ev.priority > st.parkPriority && !a.sameRuntime(st.parkRuntime, ev.runtime) && st.parkHoldsAgainst(ev) {
				a.dispatchDied(st, ev.jobID, PhaseActivityBusyPark)
				a.emitAck(ev.ack(wire.OfferOutcomeBusy))
				return
			}
			// Same-priority work for ANOTHER runtime waits out the idle holder's
			// grace (operator 2026-11-11: "STILL NO FIFO - always group the loaded
			// model of same prio"; "same prio e.g. P1 to p1 just has a smaller
			// grace"): a submitter that sends one job at a time leaves nothing
			// queued at the boundary, and joining at once swapped the model for
			// each job of an A/B/A/B pair. The queue re-offers the busy answer on
			// its own refusal ladder. A coder turn keeps joining at once: its
			// protection is the arbiter's own grace.
			if ev.priority == st.parkPriority && ev.session == "" &&
				!a.sameRuntime(st.parkRuntime, ev.runtime) &&
				a.now().Before(st.parkFrom.Add(a.idleGrace())) && st.parkHoldsAgainst(ev) {
				a.dispatchDied(st, ev.jobID, PhaseActivityBusyGrace)
				a.emitAck(ev.ack(wire.OfferOutcomeBusy))
				return
			}
			st.parkUntil = time.Time{} // the window served its join
			// the held lease carries the job: no new acquire below, unless
			// the job changes the lease's runtime (leaseMustTurn): a renewal
			// names no runtime, so the park ends here and the acquire below,
			// naming the job's runtime, is the arbiter's decision on the
			// change (CO-18d); or unless the arbiter, asked by a renewal
			// naming the job, no longer lets the held lease carry it
			// (joinHeld): the park ends as the heartbeat would end it, and the
			// acquire below is the arbiter's decision on the job (CO-60).
			mustTurn := a.leaseMustTurn(st.leaseRuntime, ev.runtime)
			if !mustTurn && ev.priority != st.leasePriority {
				// A job of another priority never rides the held lease: the
				// arbiter would weigh it at the lease's admitted priority
				// (INV-queue-4). The lease returns WITHOUT the runtime's drain
				// (the model stays loaded) and the acquire below admits the job
				// at its own priority. Live 2026-11-14 22:00 to 2026-11-15
				// 05:00: a lease admitted for a P1 job carried P2/P5 work for
				// seven hours and a waiting P2 render never got the card-1.
				if err := a.lease.Release(st.parkJobID); err != nil {
					a.dispatchDied(st, ev.jobID, PhaseActivityBusyLeaseTurn)
					a.emitAck(ev.ack(wire.OfferOutcomeBusy))
					return
				}
				st.dropLease()
			} else if mustTurn || !a.joinHeld(ev.jobID) {
				if err := a.endLease(st, st.parkJobID); err != nil {
					a.dispatchDied(st, ev.jobID, PhaseActivityBusyLeaseTurn)
					a.emitAck(ev.ack(wire.OfferOutcomeBusy))
					return
				}
				st.dropLease()
			}
		} else if err := a.endLease(st, st.parkJobID); err == nil {
			st.dropLease()
		}
	}
	if a.lease != nil && !st.leaseAcquired {
		st.phase = PhaseAcquiring
		a.emit(st)
		out, err := a.acquireLease(ev)
		// INV-execution-1: a leaseless generation is never admitted. An
		// error, a zero outcome, or an accepted outcome without its granted
		// lease id all refuse admission (fail closed) and are answered.
		if err != nil || out.Outcome != wire.OfferOutcomeAccepted || out.LeaseID == "" {
			a.dispatchDied(st, ev.jobID, PhaseActivityPreflight)
			ack := ev.ack(ackOutcome(out))
			if out.Held && ack.Outcome == wire.OfferOutcomeBusy {
				// The arbiter named a holder: only a hold on the card ending,
				// or its own hint lapsing, changes this answer, and the queue
				// waits for that (CO-9). The refusal's substance in words
				// rides beside the cause (2026-12-10, FINDINGS-card-1-flip-
				// wedge): the queue's hold is readable as WHY, not only as a
				// code.
				ack.Cause, ack.RetryAfterSecs, ack.Reason = wire.OfferCauseLeaseHeld, out.RetryAfterSecs, out.Reason
			}
			a.emitAck(ack)
			st.phase = PhaseIdle
			a.emit(st)
			return
		}
		st.leaseAcquired = true
		st.leaseID = out.LeaseID
		st.leaseRuntime = ev.runtime
		st.leasePriority = ev.priority
		st.leaseExpired = false
		st.yieldArmed = false
	}
	// Positive readiness BEFORE use (INV-execution-5/9): a fresh bounded
	// probe at every admission — never "started", never a stale cached
	// observation. The observation is TYPED (INV-execution-16): an observed
	// not-ready admits nothing (answered busy; the queue re-offers an
	// un-admitted job under its existing bounded backoff, INV-queue-8), and
	// a PENDING observation — momentarily unobservable, neither an
	// eligibility verdict nor a refusal — holds the offer briefly and
	// re-observes. No refusal is ever recorded for a pending observation:
	// no ack, no admission, no failure record. The hold runs UNDER the
	// granted lease (the lease reserves the card through the cold load; its
	// heartbeat renewal covers the load window).
	// The serve-set swap (INV-execution-8's persona-binding clause on a
	// RuntimeSet entry): make the job's bound runtime the LOADED one before
	// the probe observes it — a different loaded runtime drains and stops
	// first (exactly one of resident/peers loaded at a time; the lifecycle's
	// swap transaction). The granted lease covers the swap, renewed in the
	// job's name while it runs (renewDuring). A single-runtime client needs
	// nothing here.
	if si, ok := a.client.(ServedIdentity); ok {
		// The served-identity clause's observation (servedidentity.go): one
		// fresh probe names both readiness and the identity that serves.
		a.admitServedIdentity(st, ev, si)
		return
	}
	if rs, ok := a.client.(RuntimeSet); ok && ev.runtime != "" {
		swapCtx, swapCancel := context.WithTimeout(context.Background(), a.swapBound(ev.runtime))
		started := false
		a.renewDuring(st, ev.jobID, func() { started = rs.EnsureRuntime(swapCtx, ev.runtime) })
		swapCancel()
		if !started {
			a.dispatchDied(st, ev.jobID, PhaseActivityPreflight)
			a.emitRefusal(RefusalNotice{
				JobID: ev.jobID, Class: ClassTransient,
				Code: RunFailedCode, Phase: string(PhaseAcquiring),
			})
			a.releaseAfterFailedAdmission(st, ev.jobID)
			a.emitAck(ev.ack(wire.OfferOutcomeBusy))
			st.phase = PhaseIdle
			a.emit(st)
			return
		}
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), readinessProbeTimeout)
	observed := a.observeReadiness(probeCtx)
	cancel()
	switch observed {
	case ReadinessPending:
		// THE OFFER-TERMINUS RULE (2026-10-31, the session-killer fix): an
		// offer CONCLUDES inside the queue's ack window — a load in flight
		// answers typed busy here and the load CONTINUES in the manager's
		// backend record; the next offer accepts the moment the endpoint is
		// ready (the demand-start's bounded wait rides the rest). Holding the
		// offer across the load made its accept arrive long after the queue
		// had abandoned the offer as busy: the job then RAN on the actor with
		// the queue still showing it queued and its result landed nowhere.
		// A load in flight is NOT a refusal: the job is ACCEPTED now and the
		// run's own bounded readiness wait (cardclient.Complete's waitReady)
		// holds the forward until the endpoint is up. Answering busy here made
		// the queue park and re-offer the job while ITS OWN model loaded —
		// the only consumer waiting on its own reload (2026-10-31).
		a.emitRefusal(RefusalNotice{
			JobID: ev.jobID, Class: ClassPending,
			Code: CodeObservationPending, Phase: PhaseObservationHold,
		})
		a.startRun(st, ev)
		return
	case ReadinessNotReady:
		a.dispatchDied(st, ev.jobID, PhaseActivityPreflight)
		a.emitAck(ev.ack(wire.OfferOutcomeBusy))
		a.releaseAfterFailedAdmission(st, ev.jobID)
		st.phase = PhaseIdle
		a.emit(st)
		return
	}
	a.startRun(st, ev)
}

// swapBound is the admission swap's bound. A runtime that needs its own lease
// starts through a unit whose preflight also shuts Comfy down (or stops through a
// unit that saves what it learned), so it gets the unit's budget.
func (a *Actor) swapBound(runtime string) time.Duration {
	if rl, ok := a.lease.(RuntimeLease); ok && rl.DisclosesRuntime(runtime) {
		return runtimeDrainBound
	}
	return runtimeSwapBound
}

// acquireLease acquires the job's lease naming the runtime the job loads
// (RuntimeLease), the entry's own unit when it names none. The arbiter decides
// on that runtime: until CO-18c only a runtime that needs its own lease was
// named, so on 2026-11-13 a `card-a-q6` job acquired as the lane's `card-a-q5`,
// the host-lock spare admitted it beside an excluded runtime, and its swap emptied the card-1.
func (a *Actor) acquireLease(ev *offerEvent) (LeaseOutcome, error) {
	if rl, ok := a.lease.(RuntimeLease); ok && ev.runtime != "" {
		return rl.AcquireRuntime(ev.jobID, ev.priority, ev.runtime, ev.payload)
	}
	return a.lease.Acquire(ev.jobID, ev.priority, ev.payload)
}

// leaseMustTurn reports whether a lease held for the runtime held cannot carry
// a job for offered: the runtimes differ and either the job names a runtime —
// its swap is a runtime change the arbiter decides on the acquire that names it,
// never on a renewal, which names none (CO-18d: beside the host lock a parked
// `card-a-q5` lease could swap in `card-a-q6`) — or the held runtime needs its own
// disclosed lease, which never carries a job naming none.
func (a *Actor) leaseMustTurn(held, offered string) bool {
	rl, ok := a.lease.(RuntimeLease)
	if !ok || a.sameRuntime(held, offered) {
		return false
	}
	return offered != "" || rl.DisclosesRuntime(held)
}

// sameRuntime reports whether two served-runtime keys name the same loaded
// runtime; "" is the client's own key (the no-pin selection runs whatever the
// device holds).
// p1AnchorHeld reports whether the held lease was admitted at priority 1 —
// the A anchor of the documented same-model free-slot bypass (operator
// 2026-12-05/06). Only a P1 anchor releases the mixed-band join refusal:
// a free slot on a same-model P1 anchor admits the weaker band beside it;
// no anchor (P2..P5) keeps the refusal exactly as before (fail closed).
func p1AnchorHeld(st *state) bool {
	return st.leaseAcquired && st.leasePriority == 1
}

func (a *Actor) sameRuntime(parked, offered string) bool {
	own := a.client.Key()
	if parked == "" {
		parked = own
	}
	if offered == "" {
		offered = own
	}
	return parked == offered
}

// chainEntryRuntime resolves INV-execution-8's chain-entry clause through the
// Selector's optional ChainEntrySelector capability. A selector that does not
// implement it declares nothing (declares=false): the clause never runs on a
// guessed declaration and the persona-binding selection answers instead.
func chainEntryRuntime(s Selector, entry string) (runtimeKey string, declares, registered bool) {
	if sel, has := s.(ChainEntrySelector); has {
		return sel.EntryServedRuntime(entry)
	}
	return "", false, false
}

// entryPin resolves the pin clause through the Selector's optional
// EntryPinSelector capability, for a chain-targeted offer only: an
// un-targeted (legacy) offer names no chain entry, so nothing pins it.
func entryPin(s Selector, persona, entry string) (runtimeKey string, pinned bool) {
	if sel, has := s.(EntryPinSelector); has && entry != "" {
		return sel.EntryPin(persona, entry)
	}
	return "", false
}

// ackOutcome maps a lease decision to the closed offer-ack taxonomy
// (INV-execution-1). An unknown or empty outcome reports refused (fail
// closed); the vocabulary has one owner (core/wire).
func ackOutcome(out LeaseOutcome) string {
	switch out.Outcome {
	case wire.OfferOutcomeBusy:
		return wire.OfferOutcomeBusy
	case wire.OfferOutcomeAccepted:
		// Accepted without admission (no lease id): the offer was not taken.
		return wire.OfferOutcomeRefused
	default:
		return wire.OfferOutcomeRefused
	}
}
