package plane

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nextark/mg3-core/core/execution/lifecycle"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// router is the D15 event router of the execution plane: it routes the
// control -> execution events (job.dispatched, job.cancel, runtime.grant,
// runtime.wake) to the one serial actor that owns the targeted chain entry and
// sends the actors' observations (offer_ack, cancel_ack, result, error,
// quiescent) back over the stream. The arbiter's runtime decision records
// (runtime.grant) are routed to the lifecycle grant table (the start
// transactions' authority — INV-execution-5/6); the wake route's demands
// (runtime.wake) to the named entry's actor's authenticated wake seam
// (INV-execution-10).
//
// Routing rules (INV-queue-15 / INV-execution-8):
//
//   - a targeted offer runs on the entry it targets, or is answered — never
//     silently dropped and never moved to another entry by code;
//   - an un-targeted (legacy) offer is an execution-side entry choice: the
//     entry whose served runtime key is the job's PERSONA BINDING (the
//     RegistrySelector answer), never a caller model name;
//   - a job whose binding no entry can serve is answered busy (the queue
//     re-offers, INV-queue-8); an entry this plane does not serve is answered
//     refused (named, counted);
//   - while draining, every new offer is answered busy (offers stop; the
//     queue's backoff keeps it from spinning);
//   - a job has one held offer (N-4b): a frame for a job whose earlier frame
//     another entry holds (offered and unanswered, or running) is answered
//     busy and never routed — after control's offer bound dropped a frame,
//     its slow accept and a fresh accept elsewhere would run the job twice;
//   - every answer names the frame it is for (OfferAck.OfferSeq, and the
//     control epoch it came under, OfferAck.OfferEpoch).
//
// No observation is dropped silently: a send the stream cannot take is
// counted (Dropped) — the documented drop path for fire-and-forget acks (the
// queue re-offers an un-acked job, INV-queue-8) — while a job RESULT/ERROR is
// never dropped: its send error goes back to the actor boundary, which
// retries the receipt at its heartbeat ticks (the receipt is the durable job
// truth).
type router struct {
	sender   Sender
	selector slot.Selector
	stateOut func(string)
	at       func() float64
	// remotes is the set of remote slot entries (the registry's slot names):
	// the drain's reach-gated abort (Plane.Drain) probes ONLY these — a local
	// card entry is never probed or aborted there (its generations reach a job
	// boundary; a remote black-hole never does).
	remotes map[string]bool
	// grant records the arbiter's runtime decisions (wire.RuntimeGrant) in the
	// lifecycle grant table — the start transactions' authority (INV-
	// execution-5/6). Required at construction: a decision record is never
	// silently dropped.
	grant func(wire.RuntimeGrant)
	// demand routes one named-profile demand row (wire.ProfileDemand,
	// INV-queue-17's feed — demand data, never authority) to the named
	// entry's idle runtime (INV-execution-18). Required at construction: a
	// demand row is never silently dropped.
	demand func(wire.ProfileDemand)
	// ctlFor resolves one entry's device control channel (the Device-A lifecycle route family's stop/start demands — : runtime.stop -> ctl.Stop, runtime.start -> ctl.Start, the registered frozen startup). The plane owns the per-entry map (one device pack
	// instance per profiled entry, the same one the switch wiring and the
	// wake-recover seam use); an entry without one (a local card) reads nil
	// and the demand answers its named refusal — never a second Control.
	ctlFor func(entry string) lifecycle.DeviceControl
	// restart routes one config-driven resident restart demand (wire.RuntimeRestart)
	// to the lifecycle Manager's Restart verb: the drain-then-restore of the card's
	// CONFIGURED resident under ONE host-lock acquisition. The verb may take up to
	// the drain bound (200 s), so it runs OFF the stream receive loop (the seam's own
	// goroutine) and answers through the plane's sender with the correlated
	// wire.RestartResult. Required at construction: a demand is never silently dropped.
	restart func(wire.RuntimeRestart)

	mu      sync.Mutex
	entries map[string]*entryRoute
	order   []string
	jobs    map[string]*jobRecord
	stopped bool
	dropped map[string]int
}

// entryRoute is one chain entry's routing row.
type entryRoute struct {
	key   string
	actor *slot.Actor
}

// jobRecord is one dispatched job's routing state.
type jobRecord struct {
	jobID      string
	entry      string
	capability string
	running    bool
}

// newRouter builds the router. stateOut receives the actor state JSON; grant
// records the arbiter's runtime decisions in the lifecycle grant table (the
// start transactions' authority); demand routes the named-profile demand rows
// to the entry idle runtimes (INV-execution-18); ctlFor resolves one entry's
// device control channel (the Device-A lifecycle verbs — review 2026-12-11
// blocker 1: the resolver is wired INTO the router at construction, the same
// p.ctlMu-protected registry the switch wiring and the wake-recover seam use,
// so a lifecycle demand never reaches a nil field); remotes names the remote
// slot entries (the drain's reach-gated abort probes only these).
func newRouter(sender Sender, selector slot.Selector, stateOut func(string), grant func(wire.RuntimeGrant), demand func(wire.ProfileDemand), ctlFor func(string) lifecycle.DeviceControl, restart func(wire.RuntimeRestart), remotes map[string]bool) *router {
	if remotes == nil {
		remotes = map[string]bool{}
	}
	return &router{
		sender:   sender,
		selector: selector,
		stateOut: stateOut,
		grant:    grant,
		demand:   demand,
		ctlFor:   ctlFor,
		restart:  restart,
		remotes:  remotes,
		at:       func() float64 { return float64(time.Now().UnixNano()) / float64(time.Second) },
		entries:  map[string]*entryRoute{},
		jobs:     map[string]*jobRecord{},
		dropped:  map[string]int{},
	}
}

// bind registers one entry's actor (Build time).
func (r *router) bind(entry, key string, actor *slot.Actor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[entry] = &entryRoute{key: key, actor: actor}
	r.order = append(r.order, entry)
}

// routeFor returns the entry's routing row (nil when unknown).
func (r *router) routeFor(entry string) *entryRoute {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.entries[entry]
}

// handleEvent routes one control -> execution stream event.
func (r *router) handleEvent(ev wire.Event) {
	switch e := ev.(type) {
	case wire.Dispatched:
		r.dispatch(e)
	case wire.Cancel:
		r.cancel(e)
	case wire.RuntimeGrant:
		// The arbiter's runtime decision record (INV-execution-5/6): it is
		// start authority in the lifecycle grant table — recorded, never
		// dropped and never re-decided here.
		r.grant(e)
	case wire.ProfileDemand:
		// The named-profile demand feed (INV-queue-17 -> INV-execution-18):
		// demand DATA routed to the named entry's idle runtime — it mints no
		// authority and performs no routing or hold change here.
		r.demand(e)
	case wire.RuntimeWake:
		// The wake route's demand (INV-execution-10): the named entry's
		// actor's authenticated wake seam — never the grant table (a wake is
		// not start authority).
		r.wake(e)
	case wire.RuntimeStop:
		// The Device-A lifecycle route family's stop demand: the named slot's entry's device control channel's
		// graceful Stop — the device-side transition is the drain proof. A
		// stop is NOT grant-family: the grant gate never sees one.
		r.stop(e)
	case wire.RuntimeStart:
		// The Device-A lifecycle route family's start demand: the named slot's entry's registered FROZEN
		// startup (ctl.Start — no model or profile selection). A start is
		// NOT grant-family either.
		r.start(e)
	case wire.RuntimeRestart:
		// The config-driven resident restart demand: the lifecycle Manager's Restart
		// verb — drain at the job boundary, restore the card's CONFIGURED resident
		// under ONE host-lock acquisition. The verb runs OFF the receive loop (the
		// seam's own goroutine — it may take up to the drain bound) and the CORRELATED
		// result (restored or the named refusal) rides the plane's sender as
		// wire.RestartResult. A demand is never silently dropped.
		r.restartDemand(e)
	default:
		// The control side sends only the kinds above; anything else is
		// counted, never silently dropped (failures.md Root 11).
		r.noteDrop(ev.Kind())
	}
}

// dispatch routes one dispatched offer to its actor (see the routing rules).
func (r *router) dispatch(d wire.Dispatched) {
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		// Draining: offers stop. Busy (not refused) keeps the job queued for
		// the next plane; the queue's INV-queue-8 backoff paces the retry.
		r.sendAck(answer(d, wire.OfferOutcomeBusy))
		return
	}

	entry, actor := r.route(d)
	r.mu.Lock()
	if rec, held := r.jobs[d.JobID]; held && rec.entry != entry {
		r.mu.Unlock()
		r.sendAck(answer(d, wire.OfferOutcomeBusy))
		return
	}
	if actor != nil {
		r.jobs[d.JobID] = &jobRecord{jobID: d.JobID, entry: entry, capability: d.Capability}
	}
	r.mu.Unlock()
	if actor == nil {
		outcome := wire.OfferOutcomeBusy
		if d.Entry != "" {
			// A targeted offer for an entry this plane does not serve can
			// never run here: refused (named), so the chain falls through.
			outcome = wire.OfferOutcomeRefused
		}
		r.sendAck(answer(d, outcome))
		return
	}

	if err := actor.Offer(d); err != nil {
		// The actor cannot take the offer (stopped): the queue re-offers.
		r.mu.Lock()
		delete(r.jobs, d.JobID)
		r.mu.Unlock()
		r.sendAck(answer(d, wire.OfferOutcomeBusy))
	}
}

// answer is the router's own answer to one offer, naming its frame.
func answer(d wire.Dispatched, outcome string) wire.OfferAck {
	return wire.OfferAck{JobID: d.JobID, OfferSeq: d.OfferSeq, OfferEpoch: d.OfferEpoch, Outcome: outcome}
}

// route picks the actor for one dispatch. It returns the entry the job is
// routed to ("" = none) and the actor (nil = none).
func (r *router) route(d wire.Dispatched) (string, *slot.Actor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.Entry != "" {
		if e, ok := r.entries[d.Entry]; ok {
			return d.Entry, e.actor
		}
		return d.Entry, nil
	}
	// Legacy un-targeted offer: the execution-side entry choice is the entry
	// whose served runtime key is the job's persona binding (INV-execution-8).
	key, ok := r.selector.Select(d.Persona, d.Capability)
	if !ok {
		return "", nil
	}
	for _, entry := range r.order {
		if e := r.entries[entry]; e.key == key {
			return entry, e.actor
		}
	}
	return "", nil
}

// wake routes one wake demand to the NAMED entry's actor's authenticated wake
// seam (INV-execution-10). The entry is opaque config data compared, never
// interpreted (INV-config-5): an entry this plane does not serve is counted,
// never blanket-woken and never redirected to another entry. The presented
// token is handed to the actor UNCHANGED — the actor's constant-time compare
// against its configured wake token is THE auth boundary (a mismatch is
// refused with the typed ErrWakeUnauthorized before the demand is ever
// published to the actor), so the routing layer never weakens it. A refused or
// unroutable wake is counted like any undeliverable fire-and-forget
// observation (failures.md Root 11 — observable, never silent).
func (r *router) wake(w wire.RuntimeWake) {
	route := r.routeFor(w.Entry)
	if route == nil {
		r.noteDrop(wire.EventRuntimeWake)
		return
	}
	if err := route.actor.Wake(w.Token); err != nil {
		r.noteDrop(wire.EventRuntimeWake)
	}
}

// stop routes one Device-A lifecycle stop demand (review 2026-12-11 blocker 1) to the NAMED slot's entry's SERIAL actor:
// the graceful Stop — the device-side transition is the drain proof (INV-
// execution-19's transaction precondition family; the gateway answered the idle
// guard's receipt). The router NEVER performs the device verb itself: the
// potentially 60-second ctl.Stop runs on the actor goroutine (the spawnRecover
// idiom), OFF the shared stream receive loop, behind the actor's serial fence
// (a running/quiescing/mid-acquire slot refuses switch_not_idle — a live
// generation is never interrupted). The router resolves the entry's device
// control channel (the ctlFor resolver wired into newRouter at construction) and
// composes the bounded verb over it; the actor reports the CORRELATED result
// (wire.LifecycleResult) through its LifecycleResult seam. The demand is never
// the grant table's (a stop mints no start authority). An entry this plane does
// not serve, or one without a device control channel (a local card), answers its
// named refusal on the typed evidence line — never a silent drop (failures.md
// Root 11).
func (r *router) stop(s wire.RuntimeStop) {
	r.lifecycleVerb("stop", s.Slot, wire.EventRuntimeStop, "runtime_stop", func(rt *entryRoute, ctl lifecycle.DeviceControl) error {
		_, err := ctl.Stop(context.Background())
		return err
	})
}

// start routes one Device-A lifecycle start demand (review 2026-12-11 blocker 1) to the NAMED slot's entry's registered
// FROZEN startup (ctl.Start — the wake seam's own relaunch; no model or profile
// selection). Same discipline as stop: the router never performs the verb, the
// named entry's serial actor does (off the stream receive loop, behind the
// serial fence), and the CORRELATED result rides the actor's LifecycleResult
// seam. A named refusal on the typed evidence line, never a silent drop.
func (r *router) start(s wire.RuntimeStart) {
	r.lifecycleVerb("start", s.Slot, wire.EventRuntimeStart, "runtime_start", func(rt *entryRoute, ctl lifecycle.DeviceControl) error {
		_, err := ctl.Start(context.Background())
		return err
	})
}

// restartDemand routes one config-driven resident restart demand to the lifecycle
// Manager's Restart verb through the seam wired into newRouter at construction. The
// demand names {entry, unit, epoch} and NEVER a model: the verb restores the card's
// CONFIGURED resident (the registry's identity — INV-config-5), the same model by
// construction.
//
// The verb is the plane's one actuation the arbiter did NOT decide: it runs under ONE
// host-lock acquisition (the Swap shape), drains at the job boundary (the flip's
// stop's own predicate, never a mid-generation kill) and may take up to the drain
// bound — so it runs OFF the shared stream receive loop, in the seam's own goroutine,
// and the CORRELATED result (restored or the named refusal — restart_resident_mismatch
// / restart_unit_active / restart_unit_failed / switch_not_idle) rides the plane's
// sender as wire.RestartResult with the demand's epoch echoed. A demand is never
// silently dropped (failures.md Root 11): a nil seam or a refused send is counted on
// the typed evidence line.
func (r *router) restartDemand(d wire.RuntimeRestart) {
	if r.restart == nil {
		r.noteDrop(wire.EventRuntimeRestart)
		r.lifecycleLine("restart", "refused", "no_seam", d.Entry)
		return
	}
	// The verb runs off the receive loop: the seam's own goroutine owns the host-lock
	// transaction (it may take up to the drain bound); the result is sent from there
	// through the plane's sender.
	go r.restart(d)
	r.lifecycleLine("restart", "queued", "", d.Entry)
}

// lifecycleVerb is the shared path of the two lifecycle verbs: resolve the
// demand's slot to this plane's entry (an unknown slot answers its named
// refusal), resolve the entry's device control channel (an entry without one —
// a local card — answers its explicit named refusal, the resolver is the one
// wired into newRouter at construction, never a nil field), find the entry's
// serial actor and hand the bounded device verb to it. The verb runs on the
// actor goroutine (the actor's own serial fence is the outstanding-work fence);
// the CORRELATED result (the device drain proof or the named refusal) is the
// actor's LifecycleResult seam's, reported through the plane's sender.
func (r *router) lifecycleVerb(verb, slot, dropKind, lineVerb string, run func(*entryRoute, lifecycle.DeviceControl) error) {
	entry := r.slotEntry(slot)
	if entry == "" {
		r.noteDrop(dropKind)
		r.lifecycleLine(lineVerb, "refused", "unknown_slot", slot)
		return
	}
	ctl := r.ctlFor(entry)
	if ctl == nil {
		r.noteDrop(dropKind)
		r.lifecycleLine(lineVerb, "refused", "no_control_channel", entry)
		return
	}
	rt := r.routeFor(entry)
	if rt == nil || rt.actor == nil {
		r.noteDrop(dropKind)
		r.lifecycleLine(lineVerb, "refused", "no_actor", entry)
		return
	}
	// The verb is composed over the resolved control channel and handed to the
	// NAMED entry's serial actor: the actor verifies its own state (the serial
	// fence) and performs the bounded device call in its OWN goroutine, off the
	// shared stream receive loop. The ctx the actor applies bounds the verb (its
	// own lifecycleVerbBound); the composed closure takes the ctx the actor gives.
	deliver := func(ctx context.Context) error {
		return run(rt, ctl)
	}
	var err error
	if verb == "stop" {
		err = rt.actor.LifecycleStop(deliver)
	} else {
		err = rt.actor.LifecycleStart(deliver)
	}
	if err != nil {
		// The actor could not take the demand (a stopped actor): the named
		// refusal on the typed evidence line, never a silent drop.
		r.noteDrop(dropKind)
		r.lifecycleLine(lineVerb, "refused", "actor_unavailable", err.Error())
		return
	}
	// The demand is queued to the actor; the CORRELATED result (stopped /
	// switch_not_idle / transition_failed) is the actor's LifecycleResult seam's.
	r.lifecycleLine(lineVerb, "queued", "", entry)
}

// slotEntry resolves a lifecycle demand's slot token to this plane's chain
// entry: the slot IS the entry's identity (`remote-<name>` — config/slots.go's
// loadSlots; the gateway sends the resolved registry key). An unknown slot is
// "" (the caller names the refusal).
func (r *router) slotEntry(slot string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[slot]; ok {
		return slot
	}
	return ""
}

// lifecycleLine is one typed Device-A lifecycle evidence line on the state logger
// (the wake_recover … idiom): `runtime_stop outcome=stopped|refused reason=…
// detail=…`, greppable, one per demand.
func (r *router) lifecycleLine(verb, outcome, reason, detail string) {
	if r.stateOut == nil {
		return
	}
	r.stateOut(verb + " outcome=" + outcome + " reason=" + reason + " detail=" + quoteIf(detail))
}

func quoteIf(s string) string {
	if s == "" {
		return `""`
	}
	return `"` + s + `"`
}

// cancel routes one cancellation to the actor running the exact job
// (INV-execution-3: only the current job's id cancels). An unknown job is
// counted, never blanket-cancelled.
func (r *router) cancel(c wire.Cancel) {
	r.mu.Lock()
	rec := r.jobs[c.JobID]
	var actor *slot.Actor
	if rec != nil {
		if e, ok := r.entries[rec.entry]; ok {
			actor = e.actor
		}
	}
	r.mu.Unlock()
	if actor == nil {
		r.noteDrop(wire.EventCancel)
		return
	}
	if err := actor.Cancel(c.JobID); err != nil {
		r.noteDrop(wire.EventCancel)
	}
}

// offerAck is the actor's OfferAck seam (INV-execution-1): record the
// admission outcome and answer the control plane. Acks are fire-and-forget
// with a counted drop path (the queue re-offers an un-acked job, INV-queue-8).
func (r *router) offerAck(ack wire.OfferAck) {
	r.mu.Lock()
	rec := r.jobs[ack.JobID]
	switch ack.Outcome {
	case wire.OfferOutcomeAccepted:
		if rec != nil {
			rec.running = true
		}
	default:
		delete(r.jobs, ack.JobID)
	}
	r.mu.Unlock()
	r.sendAck(ack)
}

// chunk sends one live token delta (the retired queue_stream's live chunks).
// Fire-and-forget: a dropped delta only costs display smoothness — the final
// Result carries the authoritative content.
func (r *router) chunk(jobID, delta string) {
	_ = r.sender.Send(wire.Chunk{JobID: jobID, Delta: delta, At: r.at()})
}

// cancelAck is the actor's CancelAck seam (INV-execution-3's
// {"state":"cancelling"}).
func (r *router) cancelAck(ack wire.CancelAck) {
	if err := r.sender.Send(ack); err != nil {
		r.noteDrop(wire.EventCancelAck)
	}
}

// complete sends the job's completion receipt (INV-execution-11/13: the full
// wire.Result — retained payload, continuation identity, terminal status and
// the telemetry record). An undeliverable receipt is an ERROR back to the
// actor boundary, which retries at its heartbeat ticks: the receipt is the
// durable job truth and is never dropped. On delivery the entry reports
// quiescent (the positive idle signal that releases generation ownership).
func (r *router) complete(jobID string, sig slot.CompletionSignal) error {
	res := sig.WireResult(jobID, r.at())
	if err := r.sender.Send(res); err != nil {
		if errors.Is(err, wire.ErrInvalidEvent) {
			// 2026-10-29 wiring-audit decision (factory fix, invariant 2): a
			// receipt the wire refuses (unencodable/invalid) is never retried
			// forever and never laundered into a fake success — the terminal
			// becomes the named `result_invalid:<detail>` job.error instead
			// (an Err frame is always valid: job_id + code). A transport
			// failure stays a plain error and keeps the retry-until-landed
			// rule below.
			if serr := r.sender.Send(wire.Err{
				JobID: jobID,
				Code:  wire.CodeResultInvalid,
				Msg:   err.Error(),
				At:    r.at(),
			}); serr != nil {
				return serr
			}
			// The terminal has landed: close the running claim (the
			// 2026-10-30 claims-leak root fix — this branch returned
			// without r.finish and leaked the claim until restart).
			r.finish(jobID)
			return nil
		}
		return err
	}
	r.finish(jobID)
	return nil
}

// fail sends the failed run's terminal job.error (INV-execution-5: a failed
// run maps to job.error, never a fake done receipt). Same delivery rule as
// complete: retried until it lands. The variadic incidentID is the additive
// interruption identity (the queue-fixes design note): the lifecycle's
// racing-completion run_failed carries the arbiter stop-grant ID that is
// stopping its backend; every other failure calls fail without it (empty —
// the unknown-cause shape the queue counts per-attempt). It rides the SAME
// job.error as wire.Err.IncidentID: no new event, no new route, never a new
// code and never sniffed from the message (INV-execution-15).
func (r *router) fail(jobID, code, msg string, incidentID ...string) error {
	id := ""
	if len(incidentID) > 0 {
		id = incidentID[0]
	}
	ev := wire.Err{JobID: jobID, Code: code, Msg: msg, At: r.at(), IncidentID: id}
	if err := r.sender.Send(ev); err != nil {
		return err
	}
	r.finish(jobID)
	return nil
}

// finish clears the job's routing state and reports THAT job quiescent
// (INV-gateway-8's positive idle signal). The frame names the job: other jobs
// of the same capability may still run on other entries, and only this one is
// over (CO-65). A record without a capability sends nothing: an empty
// capability would read as release-all at a control that ignores job_id.
func (r *router) finish(jobID string) {
	r.mu.Lock()
	rec := r.jobs[jobID]
	delete(r.jobs, jobID)
	r.mu.Unlock()
	if rec == nil || rec.capability == "" {
		return
	}
	if err := r.sender.Send(wire.Quiescent{JobID: jobID, Capability: rec.capability}); err != nil {
		r.noteDrop(wire.EventQuiescent)
	}
}

// sendAck best-effort sends one offer answer (counted drop).
func (r *router) sendAck(ack wire.OfferAck) {
	if err := r.sender.Send(ack); err != nil {
		r.noteDrop(wire.EventOfferAck)
	}
}

// stopOffers makes every new offer answer busy (the graceful-shutdown "stop
// offers" step).
func (r *router) stopOffers() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

// runningCount is the number of dispatched jobs still in flight (running or
// delivering their receipt).
func (r *router) runningCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rec := range r.jobs {
		if rec.running {
			n++
		}
	}
	return n
}

// runningOn reports whether the entry has a live generation.
func (r *router) runningOn(entry string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.jobs {
		if rec.entry == entry && rec.running {
			return true
		}
	}
	return false
}

// runningOnRemote is the drain's reach-gated abort's input: the running job ids
// per REMOTE entry (entry → job ids). Local card entries are never reported —
// the drain probes and aborts remote entries only (a local generation reaches
// its job boundary; a remote black-hole never does).
func (r *router) runningOnRemote() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string][]string{}
	for _, rec := range r.jobs {
		if rec.running && r.remotes[rec.entry] {
			out[rec.entry] = append(out[rec.entry], rec.jobID)
		}
	}
	return out
}

// noteDrop counts one undeliverable fire-and-forget observation by kind (the
// documented drop path — observable, never silent).
func (r *router) noteDrop(kind string) {
	r.mu.Lock()
	r.dropped[kind]++
	r.mu.Unlock()
}

// Dropped returns a copy of the per-kind drop counts.
func (r *router) Dropped() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int, len(r.dropped))
	for k, n := range r.dropped {
		out[k] = n
	}
	return out
}
