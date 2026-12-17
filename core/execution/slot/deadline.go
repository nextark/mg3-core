package slot

import (
	"fmt"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Job wall-clock deadline (INV-execution-14).
//
// INV-execution-14: A run that exceeds the configured job wall-clock bound
// (queue.job_wall_clock_seconds, INV-config-13 — distinct from the starvation
// bound and the prepared-lease window) is terminal-typed at the slot run
// boundary: the typed wire.CodeJobWallClockExceeded job.error publishes
// exactly once IN PLACE OF any success or cancellation outcome, and the
// expiry is logged as a DeadlineNotice when it is observed. ABORT CLAUSE
// (D1, 2026-10-28 — closing the original "never interrupts" limitation): at
// the expiry the in-flight generation REQUEST is aborted at the backend
// transport boundary (the socket drops and the backend stops the job's
// inference; the model process is never signalled, killed or restarted —
// INV-execution-2/3's cooperative-abort amendment) and the typed
// `deadline_abort` evidence logs with its phase. The outcome is sticky: once
// expired, a late success or a cooperative user-cancel receipt cannot erase
// it. The boundary still proves quiescence, releases the lease and drains
// before the slot idles, and the deadline path is a wedged/unknown attempt
// (D2's cancel-abort acceptance never applies to it). 0 disables the bound.
// Owner: core/execution/slot (the deadline semantics — when the bound
// fires and what the outcome is — live here and nowhere else; the code
// vocabulary has one owner, core/wire/deadline.go).

// DeadlineNotice is the typed log record of one observed job wall-clock
// expiry (INV-execution-14: typed error + log, never an opaque string). It is
// emitted exactly once per run, at the observation, and is independent of the
// durable job.error (which publishes at the job boundary).
type DeadlineNotice struct {
	// JobID is the running job whose deadline expired.
	JobID string
	// Code is the typed outcome code (wire.CodeJobWallClockExceeded).
	Code string
	// Bound is the configured wall-clock bound (INV-config-13).
	Bound time.Duration
	// Elapsed is the run's observed wall time at expiry.
	Elapsed time.Duration
}

// deadlineFailure builds the typed deadline outcome (INV-execution-14): the
// run's terminal job.error at the boundary, replacing any success or
// cancellation receipt. The message is the old stack's bounded copy
// (MG3_JOB_WALL_CLOCK_SECS parity); the typed code is the contract and the
// elapsed measurement rides the DeadlineNotice.
func deadlineFailure(bound time.Duration) *runFailure {
	return &runFailure{
		code: wire.CodeJobWallClockExceeded,
		msg:  fmt.Sprintf("job exceeded wall-clock limit (%ds)", int(bound.Seconds())),
	}
}

// observeDeadline applies the INV-execution-14 deadline policy to the running
// generation and reports whether the bound is expired (observed now or
// earlier). The FIRST observation records the expiry, emits its typed notice
// exactly once and — when the generation is still in flight (inFlight) —
// aborts the generation REQUEST at the backend transport boundary (D1's
// abort clause; the typed `deadline_abort` evidence logs with its phase).
// Every later call reports the sticky truth without re-logging. A disabled
// bound (0), or a state with no running generation, never expires.
func (a *Actor) observeDeadline(st *state, inFlight bool) bool {
	if st.deadlineExpired {
		return true
	}
	if a.wallClock <= 0 || st.runStartedAt.IsZero() {
		return false
	}
	elapsed := a.now().Sub(st.runStartedAt)
	if elapsed <= a.wallClock {
		return false
	}
	st.deadlineExpired = true
	a.logFn(DeadlineNotice{
		JobID:   st.runningJobID,
		Code:    wire.CodeJobWallClockExceeded,
		Bound:   a.wallClock,
		Elapsed: elapsed,
	})
	if inFlight && st.runCancel != nil {
		// D1: the abort — the generation REQUEST drops at the transport; the
		// model process is never touched. The typed sticky outcome lands at
		// the job boundary when the aborted run returns.
		st.runCancel()
		st.runAborted = true
		a.emitAbort(AbortNotice{
			JobID: st.runningJobID, Kind: AbortDeadline, Phase: string(PhaseRunning),
		})
		a.emitActivity(ActivityNotice{
			JobID: st.runningJobID, Kind: ActivityReal,
			Phase: PhaseActivityDeadline, At: a.now(),
		})
	}
	return true
}

// observeConcurrentRuns applies the per-run deadline and abort-wait policy to
// every generation in a concurrent slot's run set (INV-execution-1 as amended,
// driven from stepHeartbeat). Each run carries its own wall-clock anchor and
// abort deadline, so the policy is observed per generation exactly as the
// serial floor observes its single run. An aborted run whose completion never
// landed terminalizes CONSERVATIVELY here (the typed cancelled outcome), the
// concurrent twin of stepHeartbeat's serial abort-wait expiry.
func (a *Actor) observeConcurrentRuns(st *state) {
	for i := 0; i < len(st.running); i++ {
		r := &st.running[i]
		if a.observeRunDeadline(r, true) && r.terminal == nil {
			// The wall-clock expiry terminalizes the run's boundary: the typed
			// deadline outcome publishes in place of any receipt (sticky).
			// FINDING-5 RULING (2026-12-05): the deadline aborted the request at
			// the transport boundary, but the request may still be outstanding at
			// the backend — the run is drainPending, so its capacity is retained
			// (and the shared lease) until the request ends or drain is proven.
			r.terminal = &pendingTerminal{failure: deadlineFailure(a.wallClock)}
			r.drainPending = true
		}
		// The bounded abort wait's expiry (the 2026-10-30 ESC-wedge fix,
		// concurrent twin): an aborted run whose completion never landed
		// terminalizes conservatively here — the typed cancelled outcome, the
		// quiescence-proof requirement unchanged.
		//
		// FINDING-5 RULING (2026-12-05): the caller's cancellation wait is bounded
		// (this terminal lands), but the UNRESOLVED backend request is kept counted
		// against capacity and the shared lease is retained until the request ends
		// (a completeEvent arrives) or the backend proves it drained. The run is
		// therefore marked drainPending: retryRunTerminals publishes its terminal
		// but does NOT remove it, so runCount keeps its capacity occupied and the
		// final boundary (lease release) does not open while it is outstanding.
		if r.runAborted && r.terminal == nil && !r.abortDeadline.IsZero() && !a.now().Before(r.abortDeadline) {
			sig := a.completion(ClientResult{}, servedRuntimeOf(completeEvent{jobID: r.jobID}, a.client))
			sig.ToolFollowup = false
			sig.Status = wire.ResultStatusCancelled
			r.terminal = &pendingTerminal{sig: sig}
			r.drainPending = true
		}
	}
	// Publish every classified terminal (fail closed: a terminal that fails to
	// deliver keeps its run in the set and is retried at the next tick). The
	// last landing opens the slot's final boundary (lease release / drain / idle).
	a.retryRunTerminals(st)
}

// observeRunDeadline applies the INV-execution-14 deadline policy to ONE
// concurrent-slot generation (INV-execution-1 as amended) and reports whether
// its bound is expired. It is observeDeadline's per-run twin: each run in the
// concurrent set carries its own runStartedAt/deadlineExpired/runCancel, so the
// deadline is observed per generation, exactly as the serial floor observes the
// single run. The FIRST observation records the expiry, emits its typed notice
// exactly once and — when the run is still in flight (inFlight) — aborts the
// generation REQUEST at the backend transport boundary (D1's abort clause).
func (a *Actor) observeRunDeadline(r *runningJob, inFlight bool) bool {
	if r.deadlineExpired {
		return true
	}
	if a.wallClock <= 0 || r.runStartedAt.IsZero() {
		return false
	}
	elapsed := a.now().Sub(r.runStartedAt)
	if elapsed <= a.wallClock {
		return false
	}
	r.deadlineExpired = true
	a.logFn(DeadlineNotice{
		JobID:   r.jobID,
		Code:    wire.CodeJobWallClockExceeded,
		Bound:   a.wallClock,
		Elapsed: elapsed,
	})
	if inFlight && r.runCancel != nil {
		r.runCancel()
		r.runAborted = true
		a.emitAbort(AbortNotice{
			JobID: r.jobID, Kind: AbortDeadline, Phase: string(PhaseRunning),
		})
		a.emitActivity(ActivityNotice{
			JobID: r.jobID, Kind: ActivityReal,
			Phase: PhaseActivityDeadline, At: a.now(),
		})
	}
	return true
}
