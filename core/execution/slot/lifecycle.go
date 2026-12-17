package slot

// The Device-A lifecycle verbs (runtime.stop / runtime.start) through the serial
// actor (review 2026-12-11 blocker 1, CORE_REQUESTS 2026-12-11 L307).
//
// The review's two failure modes on this path: (1) the router invoked the
// device control channel's verb DIRECTLY on the shared stream receive loop — a
// potentially 60-second device call that stalled every other entry's frames;
// (2) the stop had NO reservation against offers, so an offer in flight between
// the gateway's idle observation and the stop's consumption could be interrupted
// by the device transition.
//
// The repair moves the verb onto the NAMED entry's serial actor: the router
// resolves the entry's device control channel and hands the transition to the
// actor as a lifecycleEvent. The actor verifies its OWN state (the serial
// fence: a running, quiescing or mid-acquire slot is busy — the transition is
// refused switch_not_idle, never performed over a live generation) and performs
// the device call in its OWN goroutine (the spawnRecover idiom: the actor
// goroutine never blocks on device I/O, offers keep flowing), reporting the
// CORRELATED result (the device drain proof or the named refusal) through the
// LifecycleResult seam.
//
// The device verb is a func(ctx) error seam carried on the event (the
// Options.Recover idiom): the slot package never imports lifecycle or device-b (the
// import direction forbids it) — the plane composes the verb over the resolved
// control channel at the router and passes it here.

import (
	"context"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// lifecycleVerbBound bounds one lifecycle device verb (the device pack's own
// transition wait, up to the device's ready timeout). It mirrors
// lifecycle.DefaultRecoveryVerbTimeout (60s) — the same bounded-verb budget the
// wake-recover seam uses; the actor's backstop so a hung device can never park
// the lifecycle single-flight flag forever.
const lifecycleVerbBound = 60 * time.Second

// lifecycleEvent carries one lifecycle verb (stop/start) to the named entry's
// serial actor. verb is the closed {stop, start} vocabulary (the result's verb
// field); run is the device control channel's bounded verb, composed by the
// plane over the resolved control channel (the slot package never imports
// lifecycle or device-b — the import direction forbids it). The result is reported
// through the actor's LifecycleResult seam (wire.LifecycleResult).
type lifecycleEvent struct {
	verb string
	run  func(ctx context.Context) error
}

func (lifecycleEvent) event() {}

// LifecycleStop delivers one graceful stop demand to this actor's serial
// lifecycle fence. It never blocks: the demand is queued to the actor and its
// result is reported asynchronously through the LifecycleResult seam (the
// device transition is the drain proof). A stopped actor reports ErrStopped.
func (a *Actor) LifecycleStop(run func(ctx context.Context) error) error {
	return send(a, lifecycleEvent{verb: "stop", run: run})
}

// LifecycleStart delivers one frozen-startup relaunch demand to this actor's
// serial lifecycle fence (the same discipline as LifecycleStop: queued, never
// blocking, result through the LifecycleResult seam).
func (a *Actor) LifecycleStart(run func(ctx context.Context) error) error {
	return send(a, lifecycleEvent{verb: "start", run: run})
}

// stepLifecycle applies one lifecycle verb against the actor's serial fence
// (INV-execution-1's state machine is the fence): a slot that is RUNNING,
// QUIESCING or mid-ACQUIRE is busy — the transition is refused switch_not_idle
// and the device is NEVER touched (a live generation, an open boundary or an
// in-flight acquire is never interrupted by a device stop). Only an IDLE slot
// performs the transition, in its OWN goroutine (the spawnRecover idiom: the
// actor goroutine never blocks on device I/O, offers keep flowing), and reports
// the CORRELATED result when it lands.
func (a *Actor) stepLifecycle(st *state, ev lifecycleEvent) {
	// The serial fence: the actor's OWN acquiring/running/quiescing state is the
	// outstanding-work fence the review names. A busy slot refuses switch_not_idle.
	if st.phase != PhaseIdle {
		a.emitLifecycleResult(wire.LifecycleResult{
			Verb: ev.verb, Entry: a.entry, OK: false, Reason: "switch_not_idle"})
		return
	}
	// The single-flight flag: a second lifecycle verb during an in-flight
	// transition is refused busy (never queued behind it, never a second device
	// call) — the same discipline as the wake seam's ErrWakeBusy.
	if !a.lifecycleBusy.CompareAndSwap(false, true) {
		a.emitLifecycleResult(wire.LifecycleResult{
			Verb: ev.verb, Entry: a.entry, OK: false, Reason: "lifecycle_busy"})
		return
	}
	// The transition runs OFF the actor goroutine (the spawnRecover idiom): the
	// actor goroutine returns to its event loop (offers keep flowing) while the
	// bounded device verb runs here; its end reports the correlated result.
	go func() {
		defer a.lifecycleBusy.Store(false)
		// The actor's Run context bounds the verb (its lifetime); a directly-
		// stepped actor (no Run) has a nil ctx — fall back to Background (the
		// startRun idiom: the run's own ctx bounds the call, never a nil parent).
		parent := a.ctx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, lifecycleVerbBound)
		defer cancel()
		if ev.run == nil {
			a.emitLifecycleResult(wire.LifecycleResult{
				Verb: ev.verb, Entry: a.entry, OK: false, Reason: "transition_failed",
				Detail: "no device control channel"})
			return
		}
		if err := ev.run(ctx); err != nil {
			a.emitLifecycleResult(wire.LifecycleResult{
				Verb: ev.verb, Entry: a.entry, OK: false, Reason: "transition_failed",
				Detail: err.Error()})
			return
		}
		// The device answered its typed result: the transition's drain proof (for
		// a stop) is the device's own answer. The phase is unchanged (the device
		// transition does not admit or terminalize a job), so no emit/st transition
		// is made here — the result IS the observation.
		a.emitLifecycleResult(wire.LifecycleResult{
			Verb: ev.verb, Entry: a.entry, OK: true})
	}()
}

// emitLifecycleResult delivers one correlated lifecycle result to the
// LifecycleResult seam. The seam is optional — nil never blocks the actor (the
// result is the actor's own evidence; the composition wires it to the sender so
// the control side reads the transition's outcome).
func (a *Actor) emitLifecycleResult(res wire.LifecycleResult) {
	if a.lifecycleResult == nil {
		return
	}
	a.lifecycleResult(res)
}
