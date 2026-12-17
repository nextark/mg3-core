package slot

import (
	"context"

	"github.com/nextark/mg3-core/core/wire"
)

// releaseLease releases the granted lease of a job that will not run now and
// clears the held-lease state on success. The caller owns the failure: the job
// boundary retries idempotently; the failed-admission paths report it — a
// release that keeps failing is bounded by the lease's own TTL (INV-arbiter-9:
// a holder past its TTL is never a live holder), never unbounded.
func (a *Actor) releaseLease(st *state, jobID string) error {
	if a.lease == nil || !st.leaseAcquired {
		return nil
	}
	if err := a.endLease(st, jobID); err != nil {
		return err
	}
	st.dropLease()
	return nil
}

// endLease is the one way a held lease ends. A lease whose runtime needs its own
// (RuntimeLease) ends only on that runtime's proven unload, so the host lock it
// holds outlives the RAM it protects. A failed drain keeps the lease: the caller
// retries, and the arbiter's residency gate covers an expired one.
func (a *Actor) endLease(st *state, jobID string) error {
	if rl, ok := a.lease.(RuntimeLease); ok && rl.DisclosesRuntime(st.leaseRuntime) {
		if d, ok := a.client.(RuntimeDrainer); ok {
			ctx, cancel := context.WithTimeout(context.Background(), runtimeDrainBound)
			err := d.DrainRuntime(ctx, st.leaseRuntime)
			cancel()
			if err != nil {
				return err
			}
		}
	}
	return a.lease.Release(jobID)
}

// joinHeld asks the arbiter whether the parked lease may carry the offered job:
// one renewal naming it (CO-60). The park is a courtesy cache whose end the
// arbiter reports on a renewal (INV-execution-20); a join that waited for the
// next heartbeat to hear it ran one job past a standing stronger claim. A
// renewal that is not held, or reports a yield, answers no; the caller ends
// the park and the job's own acquire is the arbiter's decision.
func (a *Actor) joinHeld(jobID string) bool {
	r := a.lease.Renew(jobID)
	return r.Held && !r.Yield
}

// releaseAfterFailedAdmission releases the lease of an admitted-but-not-run
// job (the not-ready observation after the grant); a failed release is named
// in the typed log (never swallowed) and bounded by the lease TTL.
func (a *Actor) releaseAfterFailedAdmission(st *state, jobID string) {
	if err := a.releaseLease(st, jobID); err != nil {
		// run_failed is the closed vocabulary's generic typed code
		// (runfailure.go: no more precise closed code exists).
		a.emitRefusal(RefusalNotice{
			JobID: jobID, Class: ClassTransient,
			Code: RunFailedCode, Phase: string(PhaseAcquiring),
		})
	}
}

// stepHeartbeat renews the lease throughout inference (INV-execution-2) and
// retries an open job boundary (INV-execution-4). A renewal that fails records
// an expiry and is acted on at the job boundary only — the running generation
// is never killed or interrupted mid-flight, and renewal of a lease the card
// reports gone stops (there is nothing left to renew). While the run is in
// flight the tick also observes the job wall-clock expiry (INV-execution-14):
// the typed notice logs at the observation, the in-flight generation REQUEST
// is aborted at the backend transport boundary (D1's same-abort semantics),
// and the typed sticky outcome publishes at the boundary.
func (a *Actor) stepHeartbeat(st *state) {
	if st.pending != nil {
		a.advanceBoundary(st)
	}
	if st.phase == PhaseRunning {
		a.observeDeadline(st, true)
	}
	// INV-execution-1 as amended: a concurrent slot observes each run's
	// wall-clock deadline independently (each run carries its own anchor)
	// and terminalizes an aborted run whose completion never landed at the
	// D2 budget, exactly as the serial floor's abort-wait expiry does for
	// its single run.
	//
	// The run set's observation runs REGARDLESS of the slot's phase
	// (2026-12-05 review, finding 2): a peer run's boundary can hold the slot
	// in PhaseQuiescing while its receipt retries, and gating the run set on
	// PhaseRunning would stall every other run's deadline, abort budget and
	// pending receipt for the whole window. Each run's ticks are independent
	// of the serial floor's boundary.
	a.observeConcurrentRuns(st)
	// The bounded abort wait's expiry (2026-10-30, the ESC-wedge fix): an
	// aborted run whose completion never landed terminalizes CONSERVATIVELY
	// here (abortAccepted stays false — the quiescence proof requirement is
	// unchanged), exactly as stepComplete's abort branch would have done.
	// INV-execution-1 as amended: this is the SERIAL floor's abort branch — it
	// reads the singular runningJobID/runAborted/abortDeadline. A concurrent
	// slot (runningJobID empty, runs in the set) never enters it: its runs'
	// abort waits are observed per run by observeConcurrentRuns above.
	if st.phase == PhaseRunning && st.runningJobID != "" &&
		st.runAborted && !st.abortDeadline.IsZero() &&
		!a.now().Before(st.abortDeadline) {
		jobID := st.runningJobID
		sig := a.completion(ClientResult{}, servedRuntimeOf(completeEvent{jobID: jobID}, a.client))
		sig.ToolFollowup = false
		sig.Status = wire.ResultStatusCancelled
		st.abortAccepted = false
		st.phase = PhaseQuiescing
		st.runningJobID = ""
		st.pending = &boundary{jobID: jobID, sig: sig}
		a.emit(st)
		a.advanceBoundary(st)
		return
	}
	if a.lease == nil || !st.leaseAcquired || st.leaseExpired {
		return
	}
	// G3's quiet-card release (the 300s park's end): a parked lease whose
	// window lapsed with no work releases — "a quiet card returns to elastic
	// P5 work" (_execution_registry.py:287-293). The lease TTL's death
	// criterion bounds the no-tick case.
	parked := !st.parkUntil.IsZero() && st.runningJobID == "" && st.pending == nil
	if parked && a.now().After(st.parkUntil) {
		if err := a.endLease(st, st.parkJobID); err == nil {
			st.dropLease()
		}
		return
	}
	job := st.runningJobID
	if st.pending != nil {
		job = st.pending.jobID
	}
	if job == "" && len(st.running) > 0 {
		// INV-execution-1 as amended (2026-12-05 review, finding 3): the serial
		// floor's run has landed but joined generations remain — the heartbeat
		// renews in a REMAINING run's name, never with an empty job id (the
		// arbiter's renew.go reads an empty id as a parked batch, which a live
		// concurrent slot is not).
		job = st.running[0].jobID
	}
	r := a.lease.Renew(job)
	if !r.Held {
		// The lease expired. The job boundary observes it and releases.
		st.leaseExpired = true
		return
	}
	if r.Yield {
		st.yieldArmed = true
	}
	// INV-execution-20: a parked lease is a courtesy cache, and the arbiter's
	// yield ends it now — the waiting work takes the card this tick instead
	// of waiting out the park (the running-job case releases at its boundary,
	// advanceBoundary).
	if parked && st.yieldArmed {
		if err := a.endLease(st, st.parkJobID); err == nil {
			st.dropLease()
		}
	}
}
