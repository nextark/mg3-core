package slot

import (
	"context"
	"errors"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// servedRuntimeOf is the completion identity's source (INV-queue-13
// executed_runtime): the runtime that SERVED the run — offerEvent.runtime,
// the INV-execution-8 decision (on a ServedIdentity entry the identity the
// admission probe observed serving, else a chain entry's declared runtime,
// else the persona binding's model key). A completion with no dispatch identity (the
// external Complete path) falls back to the client's own Key().
func servedRuntimeOf(ev completeEvent, c ExecutionClient) string {
	if ev.runtime != "" {
		return ev.runtime
	}
	return c.Key()
}

// completion builds the job's completion signal (BuildCompletion) and names
// the device that ran it: this actor's own entry. Every job this actor runs
// runs on that entry — a targeted offer for another entry is refused at
// admission and an un-targeted one runs here (runJob) — so the stamp is the
// fact, never a guess from the runtime key (SE-9).
func (a *Actor) completion(res ClientResult, runtime string) CompletionSignal {
	sig := BuildCompletion(res, runtime)
	sig.ExecutedEntry = a.entry
	return sig
}

// startRun begins the admitted generation: the run state and the run
// goroutine (the shared tail of admission and of the resolved
// pending-observation hold).
func (a *Actor) startRun(st *state, ev *offerEvent) {
	st.phase = PhaseRunning
	st.runningJobID = ev.jobID
	// INV-execution-14: stamp the run's wall-clock anchor on the injected
	// clock (banned idiom 7: no time.Now in this package).
	st.runStartedAt = a.now()
	st.deadlineExpired = false
	st.runAborted = false
	st.cancelledAt = time.Time{}
	st.abortAccepted = false
	// held_by_pid (INV-execution-1): the backend child process that now holds
	// the slot, from the client's PidSource seam. A client without a backend
	// child (a remote slot) reports null — never a fabricated pid.
	st.heldByPID = nil
	if ps, ok := a.client.(PidSource); ok {
		if pid := ps.Pid(); pid > 0 {
			st.heldByPID = &pid
		}
	}
	// The run's own cancellable context (D1's INV-execution-2/3 amendment):
	// the ONLY two things that cancel it are the cooperative aborts — the
	// client cancel of this exact job and the job wall-clock expiry — both of
	// which drop the generation REQUEST at the backend transport boundary and
	// never touch the model process. The actor's own shutdown cancels it
	// through the Run context (the parent).
	runCtx := a.ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	runCtx, st.runCancel = context.WithCancel(runCtx)
	a.emit(st)
	a.emitAck(ev.ack(wire.OfferOutcomeAccepted))
	// INV-execution-17: the generation commit is REAL backend execution — the
	// one activity refresh a dispatch earns only by reaching the model.
	a.emitActivity(ActivityNotice{
		JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityRun, At: a.now(),
	})
	go a.runJob(runCtx, *ev)
}

// startConcurrent begins a SECOND (or Nth) generation on a concurrent slot
// (INV-execution-1 as amended): the slot is already running and under the
// model's declared max_concurrent_jobs. The run SHARES the held lease and the
// loaded model (one card, one weight set, N independent sessions — the
// engine's own continuous batching); it is added to the run set and its own
// run goroutine is started, exactly like the first run's startRun tail. The
// actor goroutine stays the only writer of st.
func (a *Actor) startConcurrent(st *state, ev *offerEvent) {
	r := runningJob{
		jobID:        ev.jobID,
		priority:     ev.priority,
		runtime:      ev.runtime,
		persona:      ev.persona,
		runStartedAt: a.now(),
	}
	runCtx := a.ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	runCtx, r.runCancel = context.WithCancel(runCtx)
	st.running = append(st.running, r)
	a.emit(st)
	a.emitAck(ev.ack(wire.OfferOutcomeAccepted))
	// INV-execution-17: the generation commit is REAL backend execution.
	a.emitActivity(ActivityNotice{
		JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityRun, At: a.now(),
	})
	go a.runConcurrentJob(runCtx, *ev)
}

// runConcurrentJob runs one concurrent-slot generation through the client and
// reports its result to the actor goroutine. It is runJob's concurrent twin:
// the same cancellable-context discipline (D1's INV-execution-2/3 amendment),
// the same completeEvent handoff, the same chain-entry telemetry join key.
func (a *Actor) runConcurrentJob(runCtx context.Context, ev offerEvent) {
	entry := ev.entry
	if entry == "" {
		entry = a.entry
	}
	a.installRunDelta(ev.jobID)
	defer a.clearRunDelta(ev.jobID)
	runCtx = WithRunIdentity(runCtx, RunIdentity{Runtime: ev.runtime, Subject: ev.subject, Session: ev.session})
	res, err := a.client.Complete(runCtx, ev.jobID, ev.payload, entry)
	if err != nil && res.Err == nil {
		res.Err = err
	}
	select {
	case a.events <- completeEvent{jobID: ev.jobID, res: res, runtime: ev.runtime}:
	case <-a.done:
	}
}

// installRunDelta installs the run's live-token-delta routing for jobID. A
// client that serves concurrent generations (JobDeltaSink) gets a per-job sink
// keyed by jobID — each run's deltas route to its own job and none overwrites
// another. A client that serves one run at a time (DeltaSink only) keeps its
// single sink (correct for the serial floor). nil chunkFn installs nothing.
func (a *Actor) installRunDelta(jobID string) {
	if a.chunkFn == nil {
		return
	}
	jid := jobID
	if js, ok := a.client.(JobDeltaSink); ok {
		js.SetJobDeltaSink(jid, func(delta string) { a.chunkFn(jid, delta) })
		return
	}
	if ds, ok := a.client.(DeltaSink); ok {
		ds.SetDeltaSink(func(delta string) { a.chunkFn(jid, delta) })
	}
}

// clearRunDelta clears the run's delta routing when the run ends.
func (a *Actor) clearRunDelta(jobID string) {
	if a.chunkFn == nil {
		return
	}
	if js, ok := a.client.(JobDeltaSink); ok {
		js.SetJobDeltaSink(jobID, nil)
		return
	}
	if ds, ok := a.client.(DeltaSink); ok {
		ds.SetDeltaSink(nil)
	}
}

// runJob runs one admitted generation through the client and reports its
// result to the actor goroutine. runCtx is the run's own cancellable context
// (D1's INV-execution-2/3 amendment): it is cancelled exactly for the two
// cooperative aborts — the client cancel of this job and the job wall-clock
// expiry — which drop the generation REQUEST at the backend transport
// boundary (the model process is never signalled), and by the actor's own
// shutdown through the Run context. A renewal failure never cancels it
// (INV-execution-2).
//
// The client receives the chain-entry id the offer targeted
// (wire.Dispatched.Entry — the telemetry join key the generation records as
// its Timings.Card, INV-execution-13). An un-targeted (legacy) offer runs on
// this actor's own entry, which is the join key then; an actor that serves no
// named entry passes "".
func (a *Actor) runJob(runCtx context.Context, ev offerEvent) {
	entry := ev.entry
	if entry == "" {
		entry = a.entry
	}
	// Live token deltas (the retired queue_stream): install the run's delta
	// routing. A concurrent-capable client (JobDeltaSink) gets a per-job sink;
	// a single-run client (DeltaSink only) keeps its single sink.
	a.installRunDelta(ev.jobID)
	defer a.clearRunDelta(ev.jobID)
	runCtx = WithRunIdentity(runCtx, RunIdentity{Runtime: ev.runtime, Subject: ev.subject, Session: ev.session})
	res, err := a.client.Complete(runCtx, ev.jobID, ev.payload, entry)
	if err != nil && res.Err == nil {
		res.Err = err
	}
	select {
	case a.events <- completeEvent{jobID: ev.jobID, res: res, runtime: ev.runtime}:
	case <-a.done:
	}
}

// stepComplete opens the job boundary for the running job's result
// (INV-execution-11). A peer-EOF cancel of the exact job (INV-execution-3)
// reports no continuation opportunity and the typed terminal outcome
// "cancelled"; either way the same boundary runs: the quiescence proof first
// (INV-execution-4 — or D2's documented cancel-abort acceptance for a
// cooperatively cancelled job whose abort confirmation landed inside the
// bounded budget), then the completion receipt (or the job.error of a failed
// run, INV-execution-5), the lease release and the backend drain. A stale or
// mismatched completion is ignored.
func (a *Actor) stepComplete(st *state, ev completeEvent) {
	// INV-execution-1 as amended: a concurrent slot (the model's
	// max_concurrent_jobs > 1) carries a SET of admitted generations. A
	// completion for one of them (not the serial floor's single run) lands
	// through the concurrent path: its receipt publishes, its run is removed
	// from the set, and the SHARED lease is NOT released and the slot does NOT
	// go idle while another generation still runs (advanceBoundary's
	// lease-release/drain/idle tail runs only at the LAST run's boundary).
	//
	// A concurrent run's completion lands EVEN WHILE the slot is quiescing for
	// a peer's open boundary (2026-12-05 review, finding 2): the first run's
	// boundary can hold the slot in PhaseQuiescing while its receipt retries,
	// and discarding a peer run's completion in that window lost the peer's
	// answer and left its run in the set with the shared lease never released.
	// The run set is the authority for a concurrent slot, not the phase: a
	// completion for a job in the set is always its run's own terminal.
	if ev.jobID != st.runningJobID {
		// A concurrent run's completion lands whenever its run is in the set —
		// including while the slot is quiescing for a peer's open boundary
		// (2026-12-05 review, finding 2). The phase alone is never the gate for
		// a set member: a peer's boundary retrying its receipt must not discard
		// this run's answer and strand the shared lease.
		if idx := a.indexOfRunning(st, ev.jobID); idx >= 0 {
			a.completeConcurrent(st, ev, idx)
		}
		// Any other id is a stale completion for a job this slot does not
		// admit: ignored (the actor's own runs are the only ones).
		return
	}
	if st.phase != PhaseRunning {
		// The serial floor's run completed while the slot is idle or quiescing:
		// a stale completion (the slot is not running the serial job).
		return
	}
	// D2's confirmation-budget check: this completion is the cooperative
	// cancel's abort confirmation. Inside Options.CancelAbortBudget of the
	// cancel observation, the abort may later be accepted as the job's
	// quiescence resolution when the positive proof cannot be obtained; a
	// late or absent confirmation leaves an UNKNOWN attempt on the
	// conservative path.
	if a.wasCancelled && !st.cancelledAt.IsZero() && a.cancelAbortBudget > 0 {
		if elapsed := a.now().Sub(st.cancelledAt); elapsed >= 0 && elapsed <= a.cancelAbortBudget {
			st.abortAccepted = true
		}
	}
	// INV-execution-17: the generation's own end is REAL backend execution —
	// but a cooperatively ABORTED run already anchored the activity clock at
	// its abort (D1: "the grace anchors at the cancellation moment", "never
	// reset the idle/warm grace"): a late completion never re-anchors.
	if !st.runAborted {
		a.emitActivity(ActivityNotice{
			JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityComplete, At: a.now(),
		})
	}
	// INV-execution-14: a run past its wall-clock bound is terminal-typed at
	// the boundary — the typed deadline outcome publishes in place of any
	// success or cancellation receipt (sticky: a late success or a
	// cooperative user-cancel never erases it), and the late result is
	// discarded. At expiry the in-flight generation REQUEST was already
	// aborted at the backend transport boundary (D1's same-abort semantics);
	// the boundary below still proves quiescence, releases and drains. The
	// deadline path is a wedged/unknown attempt: it keeps the conservative
	// proof requirement (D2's acceptance never applies).
	if a.observeDeadline(st, false) {
		st.abortAccepted = false
		st.phase = PhaseQuiescing
		st.runningJobID = ""
		st.pending = &boundary{jobID: ev.jobID, failure: deadlineFailure(a.wallClock)}
		a.emit(st)
		a.advanceBoundary(st)
		return
	}
	// D1's INV-execution-2/3 amendment: a cooperatively cancelled run's
	// abort result is the TYPED cancelled outcome — never a run failure. The
	// abort's own transport error (or an empty result, or a success that
	// raced the abort) is the cancel's outcome; the queue already recorded
	// "cancelling" from the ack. The retained payload of a success that
	// raced the abort rides the receipt untouched.
	if a.wasCancelled && st.runAborted && abortResult(ev.res) {
		sig := a.completion(ev.res, servedRuntimeOf(ev, a.client))
		sig.ToolFollowup = false
		sig.Status = wire.ResultStatusCancelled
		st.phase = PhaseQuiescing
		st.runningJobID = ""
		st.pending = &boundary{jobID: ev.jobID, sig: sig}
		a.emit(st)
		a.advanceBoundary(st)
		return
	}
	// INV-execution-5: a failed run maps to job.error, never a fake done
	// receipt. A run failed when it reported an error or produced no usable
	// retained result (wire.Result carries no terminal without a payload).
	// The peer-EOF cancel observation does not reclassify a failed run: a
	// real failure that raced the cancel keeps its own error terminal (never
	// replayed — INV-execution-10).
	//
	// INV-execution-15: the failure carries its typed classification from the
	// backend error decode (RunErrorOf — never re-guessed here). A hard
	// capacity refusal terminalizes as the typed `context_length_exceeded`
	// job.error with its fixed public message — zero retries, for every
	// request kind; a transient failure keeps the generic `run_failed`
	// terminal. The classified evidence logs exactly once at the boundary.
	if ev.res.Err != nil || len(ev.res.Payload) == 0 || string(ev.res.Payload) == "null" {
		typed := RunErrorOf(ev.res.Err)
		var incomplete errIncompleteCompletionMsg
		if errors.As(ev.res.Err, &incomplete) {
			// 2026-10-29 wiring-audit decision (factory fix, invariant 2): a
			// result body that is genuinely invalid (unparseable, no choices;
			// since 2026-11-14 also no finish reason or no output — not an
			// answer, ParseCompletion) terminalizes the NAMED `result_invalid:<detail>` error — never
			// the generic run failure and never a fake success.
			typed = NewRunError(ClassTransient, wire.CodeResultInvalid, incomplete.detail)
		} else if typed == nil {
			typed = NewRunError(ClassTransient, RunFailedCode, "run produced no retained result")
		}
		a.emitRefusal(RefusalNotice{
			JobID: ev.jobID, Class: typed.Class, Code: typed.Code, Phase: PhaseRun,
		})
		st.phase = PhaseQuiescing
		st.runningJobID = ""
		st.pending = &boundary{jobID: ev.jobID, failure: &runFailure{code: typed.Code, msg: typed.Msg, incidentID: typed.IncidentID}}
		a.emit(st)
		a.advanceBoundary(st)
		return
	}
	sig := a.completion(ev.res, servedRuntimeOf(ev, a.client))
	if a.wasCancelled {
		// INV-execution-3: a cancelled completion reports no continuation
		// opportunity and the terminal status "cancelled" (wire.Result.Status).
		sig.ToolFollowup = false
		sig.Status = wire.ResultStatusCancelled
	}
	st.phase = PhaseQuiescing
	st.runningJobID = ""
	st.pending = &boundary{jobID: ev.jobID, sig: sig}
	a.emit(st)
	a.advanceBoundary(st)
}

// indexOfRunning returns the index of jobID in the concurrent run set, or -1
// when the slot does not admit it (the serial floor's single run is not in the
// set — it is st.runningJobID).
func (a *Actor) indexOfRunning(st *state, jobID string) int {
	for i, r := range st.running {
		if r.jobID == jobID {
			return i
		}
	}
	return -1
}

// completeConcurrent lands one concurrent-slot generation's completion (INV-
// execution-1 as amended): its receipt (or job.error) publishes, its run is
// removed from the set, and the SHARED lease is NOT released and the slot does
// NOT go idle while another generation still runs. The actor goroutine stays
// the only writer of st; the receipt lands fail-closed and is retried at
// heartbeat ticks until it lands, exactly like the serial boundary's receipt.
func (a *Actor) completeConcurrent(st *state, ev completeEvent, idx int) {
	r := &st.running[idx]
	// FINDING-5 RULING (2026-12-05): a completeEvent for a drainPending run means
	// its backend REQUEST ENDED (the run goroutine returned — Complete came back).
	// The run's terminal already published (the caller's wait was bounded); this is
	// the evidence the request ended, so the run's capacity is released and it is
	// removed from the set. The completion's own result is superseded by the already
	// published terminal (the deadline/cancel outcome) — it is never republished.
	if r.drainPending {
		if r.runCancel != nil {
			r.runCancel() // release the run's context from its parent (idempotent)
			r.runCancel = nil
		}
		st.running = append(st.running[:idx], st.running[idx+1:]...)
		a.emit(st)
		// The run set may now be empty: open the final boundary (lease release /
		// drain / idle) if the serial floor's run has also landed.
		if len(st.running) == 0 && st.phase == PhaseRunning && st.runningJobID == "" {
			st.phase = PhaseQuiescing
			st.pending = &boundary{jobID: "", releaseOnly: true}
			a.emit(st)
			a.advanceBoundary(st)
		}
		return
	}
	// INV-execution-17 / D1: a cooperatively aborted run already anchored the
	// activity clock at its abort; a late completion never re-anchors.
	if !r.runAborted {
		a.emitActivity(ActivityNotice{
			JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityComplete, At: a.now(),
		})
	}
	// INV-execution-14: a run past its wall-clock bound is terminal-typed at
	// its boundary — the typed deadline outcome publishes in place of any
	// success or cancellation receipt (sticky).
	if a.observeRunDeadline(r, false) {
		r.terminal = &pendingTerminal{failure: deadlineFailure(a.wallClock)}
		a.retryRunTerminals(st)
		return
	}
	// D1's INV-execution-2/3 amendment: a cooperatively cancelled run's abort
	// result is the TYPED cancelled outcome — never a run failure.
	if r.runAborted && abortResult(ev.res) {
		sig := a.completion(ev.res, servedRuntimeOf(ev, a.client))
		sig.ToolFollowup = false
		sig.Status = wire.ResultStatusCancelled
		r.terminal = &pendingTerminal{sig: sig}
		a.retryRunTerminals(st)
		return
	}
	// INV-execution-5: a failed run maps to job.error, never a fake done
	// receipt. INV-execution-15: the failure carries its typed classification.
	if ev.res.Err != nil || len(ev.res.Payload) == 0 || string(ev.res.Payload) == "null" {
		typed := RunErrorOf(ev.res.Err)
		var incomplete errIncompleteCompletionMsg
		if errors.As(ev.res.Err, &incomplete) {
			typed = NewRunError(ClassTransient, wire.CodeResultInvalid, incomplete.detail)
		} else if typed == nil {
			typed = NewRunError(ClassTransient, RunFailedCode, "run produced no retained result")
		}
		a.emitRefusal(RefusalNotice{
			JobID: ev.jobID, Class: typed.Class, Code: typed.Code, Phase: PhaseRun,
		})
		r.terminal = &pendingTerminal{failure: &runFailure{code: typed.Code, msg: typed.Msg, incidentID: typed.IncidentID}}
		a.retryRunTerminals(st)
		return
	}
	sig := a.completion(ev.res, servedRuntimeOf(ev, a.client))
	if r.runAborted {
		// INV-execution-3: a cancelled completion reports no continuation
		// opportunity and the terminal status "cancelled".
		sig.ToolFollowup = false
		sig.Status = wire.ResultStatusCancelled
	}
	r.terminal = &pendingTerminal{sig: sig}
	a.retryRunTerminals(st)
}

// retryRunTerminals attempts to publish every run set's classified terminal
// (INV-execution-1 as amended) and removes the runs whose terminal landed. A
// terminal that fails to deliver keeps its run in the set with the terminal
// still set: the next heartbeat tick retries it (fail closed — the durable job
// truth is never dropped, and a failed receipt never wedges the run). After
// the retries, if the run set is now empty and the slot is running, the
// boundary opens for the last landing (lease release / drain / idle): the
// LAST run's landing owns those (advanceBoundary).
func (a *Actor) retryRunTerminals(st *state) {
	if len(st.running) == 0 {
		// INV-execution-1 as amended: the serial floor (or a fully-landed
		// concurrent slot) has no run set to retry. When the slot is still
		// running with no runs left, the last landing closed the last generation
		// — open the final boundary (quiescence proof, lease release, drain,
		// idle). The boundary is open with no receipt to publish: its jobID is
		// empty and its stages run release/drain/idle only.
		if st.phase == PhaseRunning && st.runningJobID == "" {
			st.phase = PhaseQuiescing
			st.pending = &boundary{jobID: "", releaseOnly: true}
			a.emit(st)
			a.advanceBoundary(st)
		}
		return
	}
	changed := false
	for i := 0; i < len(st.running); {
		r := &st.running[i]
		if r.terminal == nil {
			i++
			continue
		}
		// FINDING-5 RULING (2026-12-05, INV-execution-11): a joined run's
		// TOOL-CALL receipt authorizes a continuation, so it must satisfy the
		// existing quiescence requirement BEFORE it publishes — the serial floor's
		// boundary proves quiescence before its receipt (advanceBoundary). A
		// tool-call receipt whose proof is not yet positive fails closed here and is
		// retried at the next heartbeat tick; a job.error and a non-tool receipt
		// carry no continuation, so they publish without the proof (the receipt is
		// the durable job truth, never dropped).
		if r.terminal.failure == nil && r.terminal.sig.ToolFollowup && !r.proved {
			proof, err := a.quiescence(r.jobID)
			if err != nil || proof.ValidFor(a.slotID) != nil {
				i++ // fail closed: the tool-followup receipt is retried at the next tick
				continue
			}
			r.proved = true
		}
		var err error
		if r.terminal.failure != nil {
			err = a.failing(r.jobID, r.terminal.failure.code, r.terminal.failure.msg, r.terminal.failure.incidentID)
		} else {
			err = a.completing(r.jobID, r.terminal.sig)
		}
		if err != nil {
			// fail closed: the terminal is retried at the next heartbeat tick.
			i++
			continue
		}
		// FINDING-5 RULING (2026-12-05): the terminal landed, but a run whose
		// backend request is UNRESOLVED (drainPending — the abort-wait or the
		// wall-clock deadline fired while the generation REQUEST was still
		// outstanding) KEEPS ITS CAPACITY and retains the shared lease. The run is
		// NOT removed here: its capacity stays counted against the slot and the
		// final boundary (lease release) does not open while it is outstanding. It
		// is removed only when the request ENDS — a completeEvent for this jobID
		// arrives (stepComplete's drainPending branch) — or the backend proves it
		// drained. The terminal already published above (the caller's wait is
		// bounded); only the removal is deferred.
		if r.drainPending {
			i++
			continue
		}
		// The landed run's context is released when its terminal lands (2026-12-05
		// review, finding 7): a completed joined run's cancellable child context
		// must not stay attached to the actor lifetime until plane shutdown. The
		// serial floor releases its run's context at the boundary (advanceBoundary);
		// a joined run releases it here, exactly when its terminal publishes.
		if r.runCancel != nil {
			r.runCancel() // release the run's context from its parent (idempotent)
			r.runCancel = nil
		}
		// The landed run's departure is recorded (review 2026-12-11
		// blocker 2): its terminal just published, so the attempt ended. The NEXT
		// report carries it as DepartedJobID (the last landing wins), so the
		// control's attempt-scoped reconcile terminalizes each landed run's own
		// still-running row — never a later accept's.
		a.noteDeparture(r.jobID)
		st.running = append(st.running[:i], st.running[i+1:]...)
		changed = true
	}
	if changed {
		a.emit(st)
		// INV-execution-1 as amended: when the run set is now empty and the slot
		// is still running, the last landing closed the last generation — open
		// the final boundary (quiescence proof, lease release, drain, idle).
		if st.phase == PhaseRunning && st.runningJobID == "" {
			st.phase = PhaseQuiescing
			st.pending = &boundary{jobID: "", releaseOnly: true}
			a.emit(st)
			a.advanceBoundary(st)
		}
	}
}

// dropRun removes the run at idx from the concurrent set and emits the state.
// The slot stays PhaseRunning while any run remains; the caller (the heartbeat)
// drives the last run's boundary.
func (a *Actor) dropRun(st *state, idx int) {
	st.running = append(st.running[:idx], st.running[idx+1:]...)
	a.emit(st)
}

// abortResult reports whether a cooperatively cancelled run's result IS the
// abort's own outcome (D1): no error at all (including a success that raced
// the abort), an unfinished result the abort cut short (ParseCompletion's
// answer rule: no finish reason or no output), OR any result the abort's
// transport produced — an EMPTY body (no payload and no error), an
// incomplete-completion body the abort cut before the backend answered
// (ParseCompletion's named `result_invalid` detail), or the exact
// context-cancellation error of the aborted request.
//
// The abort is the run's last real-execution moment: once the actor recorded
// the cooperative cancel, the run's OWN transport outcome IS the cancel's
// outcome and lands the typed cancelled terminal — never `result_invalid`.
// The 2026-12-10 17:15 incident: an ESC of a generating P1 run aborted its
// request; the transport answered an empty body, which the old read rejected
// as a non-unfinished incomplete, so the run terminalized `result_invalid`
// instead of `cancelled` — the cancel observation was discarded by the
// failure branch. A real BACKEND failure that raced the cancel (a typed
// RunError the decode owner classified — a capacity refusal, an auth failure,
// a backend error body) is NOT the abort's outcome and keeps its own
// run_failed terminal (INV-execution-5: the cancel observation never
// reclassifies a failed run).
func abortResult(res ClientResult) bool {
	var cut errIncompleteCompletionMsg
	if res.Err == nil {
		// No error at all: a success that raced the abort, or an empty body
		// the abort cut before the backend answered anything. Both are the
		// abort's outcome (a cancelled result MAY carry no retained payload,
		// D1's cancelled-payload rule).
		return true
	}
	if errors.Is(res.Err, context.Canceled) {
		// The exact context-cancellation error of the aborted request
		// (completionFailure keeps the chain unwrappable).
		return true
	}
	if errors.As(res.Err, &cut) {
		// ParseCompletion's named incomplete detail — the backend never
		// delivered an answer the run boundary could accept (no finish reason,
		// no output, or a body that is not a completion). On an ABORTED run the
		// abort cut the turn before the backend answered, so this incomplete is
		// the CUT'S ARTIFACT, not a run failure: it is the abort's outcome and
		// lands the typed cancelled terminal. The 2026-12-10 17:15 incident's
		// empty body took exactly this shape (unfinished=false) and the old
		// read rejected it into `result_invalid`, discarding the cancel.
		return true
	}
	// Everything else is a real failure that raced the cancel and keeps its
	// own terminal (INV-execution-5: the cancel observation never reclassifies
	// a failed run — a capacity refusal, an auth failure, a backend error body
	// the decode owner classified). Fail closed: an untyped error is not the
	// abort's outcome.
	return false
}

// stepCancel observes peer-EOF of the exact job (INV-execution-3 as amended
// by D1): only the current job's id cancels; a mismatched id is ignored
// (never a blanket cancel). The cancel is the COOPERATIVE ABORT — it drops
// the in-flight generation REQUEST at the backend transport boundary (the
// backend stops the job's inference; the model process is never signalled,
// killed or restarted) and the typed cancelled outcome lands at the job
// boundary. The idle/warm grace anchors at the cancellation moment (the
// abort is the run's last real-execution instant) and is never reset after
// it. The ack still reports {"state":"cancelling"}.
func (a *Actor) stepCancel(st *state, ev cancelEvent) {
	// INV-execution-1 as amended: a concurrent slot carries a SET of admitted
	// generations. A cancel for one of them (not the serial floor's single run)
	// aborts THAT run's generation REQUEST and anchors its own abort clock —
	// the shared state (wasCancelled/cancelledAt/runCancel) belongs to the
	// serial floor's single run and is never touched for a concurrent run.
	//
	// A concurrent run's cancel lands whenever its run is in the set — including
	// while the slot is quiescing for a peer's open boundary (2026-12-05 review,
	// finding 2): discarding a peer run's cancel in that window left its run
	// running past the abort and its answer undeliverable.
	if ev.jobID != st.runningJobID {
		if idx := a.indexOfRunning(st, ev.jobID); idx >= 0 {
			a.cancelConcurrent(st, ev, idx)
		}
		return
	}
	if st.phase != PhaseRunning {
		// The serial floor's run cancelled while the slot is idle or quiescing:
		// a stale cancel (the slot is not running the serial job).
		return
	}
	a.wasCancelled = true
	st.cancelledAt = a.now()
	// D1: abort the in-flight generation request at the backend transport
	// boundary — the socket drops, the backend stops this job's inference,
	// and NOTHING touches the model process (no signal, no stop, no restart).
	if st.runCancel != nil {
		st.runCancel()
	}
	st.runAborted = true
	// The bounded abort wait (2026-10-30): the completion normally arrives
	// within milliseconds of the transport abort and drives the terminal
	// below; when it never does, stepHeartbeat's expiry frees the entry at
	// the D2 budget instead of wedging the card until restart.
	if a.cancelAbortBudget > 0 {
		st.abortDeadline = a.now().Add(a.cancelAbortBudget)
	}
	// INV-execution-17 / D1: the abort is the run's LAST real-execution
	// moment — the idle/warm grace anchors at the cancellation moment and is
	// never reset after it (the late completion never re-anchors).
	a.emitActivity(ActivityNotice{
		JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityCancelAbort, At: st.cancelledAt,
	})
	a.cancelAck(wire.CancelAck{JobID: ev.jobID, State: wire.CancelAckStateCancelling})
}

// cancelConcurrent aborts one concurrent-slot generation's REQUEST (INV-
// execution-1 as amended, INV-execution-3/D1): the socket drops, the backend
// stops this job's inference, and NOTHING touches the model process. The run's
// own abort clock is anchored; the bounded abort wait (the 2026-10-30 wedge
// fix) terminalizes it at the D2 budget if its completion never lands. The
// shared state belongs to the serial floor's single run and is never touched.
func (a *Actor) cancelConcurrent(st *state, ev cancelEvent, idx int) {
	r := &st.running[idx]
	r.cancelledAt = a.now()
	if r.runCancel != nil {
		r.runCancel()
	}
	r.runAborted = true
	if a.cancelAbortBudget > 0 {
		r.abortDeadline = a.now().Add(a.cancelAbortBudget)
	}
	a.emitActivity(ActivityNotice{
		JobID: ev.jobID, Kind: ActivityReal, Phase: PhaseActivityCancelAbort, At: r.cancelledAt,
	})
	a.cancelAck(wire.CancelAck{JobID: ev.jobID, State: wire.CancelAckStateCancelling})
}

// The run-failure code vocabulary has one owner: see runfailure.go
// (RunFailedCode and its closed siblings, INV-execution-15).

// runFailure is the one open boundary's terminal error (INV-execution-5).
type runFailure struct {
	code string
	msg  string
	// incidentID is the execution owner's interruption identity (the queue-fixes
	// design note): the arbiter stop-grant ID when this failure's RunError
	// carried one (the lifecycle's racing-completion path). Additive and opaque
	// (INV-config-5): it rides the boundary's job.error (wire.Err.IncidentID)
	// and is EMPTY for every failure whose cause is not a known in-flight stop
	// (a deadline, a transport EOF, an unknown fault) — never a guessed id.
	incidentID string
}

// boundary is the one open job boundary (INV-execution-4). The stages run in
// contract order — quiescence proof, completion receipt (or job.error for a
// failed run), lease release, backend drain — and a failing stage is retried
// at the next heartbeat tick (fail closed: the slot never goes idle until
// every stage has succeeded). Stages that succeeded never run twice.
type boundary struct {
	jobID string
	// sig is the completion receipt; exactly one of sig/failure publishes.
	sig CompletionSignal
	// failure is the failed run's terminal error (job.error), nil on success.
	failure *runFailure
	// releaseOnly marks a concurrent slot's FINAL boundary (INV-execution-1 as
	// amended): the last run's receipt already published through the run set's
	// retry path, so there is no receipt or failure to publish here — the
	// boundary runs quiescence proof, lease release, drain and idle only.
	releaseOnly bool
	proved      bool
	published   bool
	released    bool
	drained     bool
}

// advanceBoundary runs the open job boundary as far as it can. The quiescence
// resolution gates everything after it: without a positive proof — or D2's
// documented cancel-abort acceptance — there is no completion signal, no
// job.error, no release and no idle (INV-execution-4/11). The receipt (or the
// failed run's job.error) lands as soon as the proof is resolved — it is the
// durable job truth — and the lease release and backend drain follow it.
func (a *Actor) advanceBoundary(st *state) {
	b := st.pending
	if b == nil {
		return
	}
	// A releaseOnly boundary (a concurrent slot's FINAL boundary, INV-execution-1
	// as amended) has no receipt or failure to publish — the last run's terminal
	// already landed through the run set's retry path. It still REQUIRES the
	// quiescence proof before releasing the lease (INV-execution-4: the card is
	// proven idle before the lease ends; the proof checks sibling slots, and the
	// jobID is unused by it), then runs release/drain/idle only.
	if !b.proved {
		proof, err := a.quiescence(b.jobID)
		if err == nil && proof.ValidFor(a.slotID) == nil {
			b.proved = true
		} else if !b.releaseOnly && st.abortAccepted {
			// D2 (INV-execution-4's cancel-abort acceptance): a cooperatively
			// CANCELLED job whose abort confirmation landed inside the
			// bounded budget resolves its quiescence on the cancel's own
			// socket abort when the positive idle proof cannot be obtained.
			// It claims no observed abort and NEVER authorises a stop (warm
			// state preserved; no destructive fallback runs for a cancelled
			// attempt). An unknown or crashed attempt is not eligible and
			// keeps the conservative fail-closed proof requirement.
			st.abortAccepted = false
			b.proved = true
			a.emitAbort(AbortNotice{
				JobID: b.jobID, Kind: AbortCancelAccepted, Phase: string(PhaseQuiescing),
			})
		} else {
			return // fail closed: retried at the next heartbeat tick
		}
	}
	// A releaseOnly boundary has nothing to publish (its receipt landed through
	// the run set's retry path); mark it published and run release/drain/idle.
	if b.releaseOnly {
		b.published = true
	} else if !b.published {
		var err error
		if b.failure != nil {
			// INV-execution-5: a failed run maps to job.error.
			err = a.failing(b.jobID, b.failure.code, b.failure.msg, b.failure.incidentID)
		} else {
			err = a.completing(b.jobID, b.sig)
		}
		if err != nil {
			return // fail closed: the receipt is retried until it lands
		}
		b.published = true
	}
	// INV-execution-1 as amended: while a concurrent slot still admits other
	// generations (the run set is non-empty), this boundary's job is one of
	// several sharing ONE lease and ONE loaded model. Its receipt has already
	// landed above; the shared lease is NOT released, the backend is NOT
	// drained and the slot does NOT go idle — the LAST run's boundary owns
	// those. The slot returns to PhaseRunning (the serial floor's run has
	// landed; runningJobID stays empty) with the run set intact, so the
	// remaining concurrent runs' completions keep landing through stepComplete.
	if len(st.running) > 0 {
		st.phase = PhaseRunning
		st.pending = nil
		// The landed run's per-run scalars are cleared: the serial floor's run
		// has landed, and a stale anchor/abort state must never drive a spurious
		// deadline or abort observation for the runs still in the set.
		st.runStartedAt = time.Time{}
		st.deadlineExpired = false
		st.runAborted = false
		st.cancelledAt = time.Time{}
		st.abortDeadline = time.Time{}
		st.abortAccepted = false
		if st.runCancel != nil {
			st.runCancel() // release the landed run's context (idempotent)
			st.runCancel = nil
		}
		a.wasCancelled = false
		a.emit(st)
		return
	}
	if !b.released && a.lease != nil && st.leaseAcquired {
		// G3's warm-window park (the 300s contention-park semantics): the
		// boundary HOLDS the lease for the job's persona idle_hold window —
		// follow-up work joins it (the warm join above) instead of the
		// per-job acquire/start/release cycle that flipped the model per
		// job. The window's end (stepHeartbeat) or the next lapsed join
		// releases the quiet card; the lease TTL bounds anything in between.
		// INV-execution-20: an armed yield (the arbiter reported waiting work
		// on a renewal) cancels the park — the boundary releases outright.
		// ROW L52 part 2b: a FAILED run whose failure carries the arbiter
		// stop's grant identity (L337's IncidentID — only ever set while the
		// arbiter's stop is in flight) never parks either: the run the stop
		// interrupted is over, and a claim parked past the stop outlives it to
		// the dead-reap while the stop was made for. A PLAIN failed run (empty
		// id, no yield) keeps the D5 warm-park — the standing lease outliving
		// the job is the law.
		if hold := a.idleHoldFor(st.jobPersona); hold > 0 && !st.yieldArmed &&
			!(b.failure != nil && b.failure.incidentID != "") {
			st.parkFrom = a.now()
			st.parkUntil = st.parkFrom.Add(hold)
			st.parkJobID = b.jobID
			st.parkPriority = st.jobPriority // the incumbent's priority: the warm join's comparison
			st.parkRuntime = st.jobRuntime   // the incumbent's runtime: the same-model join
			b.released = true                // the boundary step: the park window owns the lease
		} else if err := a.endLease(st, b.jobID); err != nil {
			return // fail closed: Release is idempotent, so retrying is safe
		} else {
			b.released = true
			st.dropLease()
		}
	}
	if !b.drained {
		// INV-execution-5: the drain proof is data. A missing or non-positive
		// proof keeps the boundary open (fail closed) and the drain is
		// retried at heartbeat ticks until it is proven.
		proof, err := a.client.Release()
		if err != nil || !proof.Proven {
			return
		}
		b.drained = true
	}
	st.pending = nil
	st.phase = PhaseIdle
	// The departure is recorded (review 2026-12-11 blocker 2): the attempt
	// that just ended is the departed id the NEXT idle report carries
	// (DepartedJobID), so the control's attempt-scoped reconcile terminalizes
	// exactly this attempt's still-running row — never a later accept's. A
	// releaseOnly boundary (a concurrent slot's final boundary) carries an empty
	// jobID: its runs' terminals already landed through the run set's retry path,
	// so there is no single departed attempt to name (each of those runs stamped
	// its own departure at its own publish — retryRunTerminals).
	a.noteDeparture(b.jobID)
	st.heldByPID = nil // the drain is proven: the backend child no longer holds the slot
	st.leaseExpired = false
	st.runStartedAt = time.Time{}
	st.deadlineExpired = false
	st.runAborted = false
	st.cancelledAt = time.Time{}
	st.abortAccepted = false
	if st.runCancel != nil {
		st.runCancel() // release the run context from its parent (idempotent)
		st.runCancel = nil
	}
	a.wasCancelled = false
	a.emit(st)
}

// noteDeparture records the attempt that just ended (review 2026-12-11 blocker 2): the departed id the NEXT idle
// report carries as DepartedJobID, so the control's attempt-scoped reconcile
// terminalizes exactly this attempt's still-running row. An empty id (a
// releaseOnly boundary, or a slot that never ran) records no departure — a pure
// idle report is then a no-op (never entry-empty permission to terminalize the
// current set). The last departure wins: a later attempt's departure replaces an
// unreported one (the control terminalizes the attempt that ACTUALLY ended last).
func (a *Actor) noteDeparture(jobID string) {
	if jobID == "" {
		return
	}
	a.departed = jobID
}
