package slot

import (
	"context"
)

// stepWake re-probes a remote slot's backend at the wait boundary (INV-
// execution-10's event seam; the cold-start, grace, latch and terminal-
// recovery machinery lives in core/execution/lifecycle). A local slot is
// inert to a wake, and a wake never disturbs a running or quiescing slot — it
// is observed only at the wait boundary. The wake reached this point already
// authenticated (Wake checks the token before publishing) and the probe is
// bounded so a hung endpoint cannot stall the actor's heartbeats. When the
// probe FAILS and Options.Recover is wired, ONE bounded relaunch attempt is
// spawned in its own goroutine (the actor goroutine never blocks on device
// I/O — offers keep flowing); its completion re-probes here through
// recoverDoneEvent. A second wake during an in-flight attempt is dropped and
// counted at delivery (ErrWakeBusy); a wake already queued before the attempt
// began is dropped at the spawn guard below — idempotent demand the attempt's
// completion re-probe subsumes, never queued behind the attempt.
func (a *Actor) stepWake(st *state) {
	if a.lease != nil || (st.phase != PhaseIdle && st.phase != PhaseAcquiring) {
		return
	}
	if a.wakeProbe(st) || a.recover == nil {
		return
	}
	if !a.recovering.CompareAndSwap(false, true) {
		return // an attempt is already in flight: never two concurrent relaunches
	}
	a.spawnRecover()
}

// stepRecoverDone applies the recover-completion half of the wake seam (INV-
// execution-10): one bounded readiness re-probe and the ordinary wake phase
// rules, still only at the wait boundary (a wake/recover never disturbs a
// running or quiescing slot — the same guard as stepWake). It never
// re-spawns: re-arming the demand is the caller's next wake.
func (a *Actor) stepRecoverDone(st *state) {
	if a.lease != nil || (st.phase != PhaseIdle && st.phase != PhaseAcquiring) {
		return
	}
	a.wakeProbe(st)
}

// wakeProbe runs the wake seam's bounded readiness probe and the existing
// phase rules: a ready endpoint closes a pending acquire (Acquiring -> Idle);
// a failing probe marks the slot acquiring (recovery pending). It reports the
// observed readiness.
func (a *Actor) wakeProbe(st *state) bool {
	ctx, cancel := context.WithTimeout(context.Background(), readinessProbeTimeout)
	defer cancel()
	if a.client.Readiness(ctx) {
		if st.phase == PhaseAcquiring {
			st.phase = PhaseIdle
			a.emit(st)
		}
		return true
	}
	if st.phase == PhaseIdle {
		st.phase = PhaseAcquiring
		a.emit(st)
	}
	return false
}

// spawnRecover runs ONE relaunch attempt off the actor goroutine (the actor
// never blocks on device I/O) and reports its end back at the wait boundary
// (recoverDoneEvent). The goroutine is bounded by the Run context plus
// wakeRecoverBound; the single-flight flag the caller CAS'd clears when the
// attempt ends — before the done event lands, so fresh demand is never
// starved by a finished attempt.
func (a *Actor) spawnRecover() {
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		defer func() {
			a.recovering.Store(false)
			select {
			case a.events <- recoverDoneEvent{}:
			case <-a.done:
			}
		}()
		ctx, cancel := context.WithTimeout(parent, wakeRecoverBound)
		defer cancel()
		// The attempt's typed outcome is its own evidence (the composition's
		// `wake_recover …` line); the actor only needs its end.
		_ = a.recover(ctx)
	}()
}
