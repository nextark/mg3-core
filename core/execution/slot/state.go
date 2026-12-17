package slot

import (
	"context"
	"encoding/json"
	"time"
)

// Phase is the slot actor's state machine (INV-execution-1: exactly one phase;
// the contract's slot-actor state JSON names it). A slot admits one generation
// at a time, so only RUNNING carries a running job id.
type Phase string

const (
	// PhaseIdle: no lease held and no in-flight job.
	PhaseIdle Phase = "idle"
	// PhaseAcquiring: the actor is acquiring its slot but not running — a
	// lease offer is outstanding (the blocking Acquire window on a local
	// slot), or a remote slot's wake found its endpoint not ready and
	// recovery is pending (INV-execution-10's seam).
	PhaseAcquiring Phase = "acquiring"
	// PhaseRunning: one job holds the slot.
	PhaseRunning Phase = "running"
	// PhaseQuiescing: the job is finished and its boundary is open: the
	// quiescence proof runs before the lease releases (INV-execution-4).
	PhaseQuiescing Phase = "quiescing"
)

// pendingTerminal is one concurrent run's classified terminal waiting to land
// (INV-execution-1 as amended): a completion receipt (sig) or a job.error
// (failure). It is set when the run's result is classified and published
// fail-closed — retried at heartbeat ticks until it lands — so a receipt that
// fails to deliver never wedges the run in the set (the durable job truth is
// never dropped). Exactly one of sig/failure is non-nil.
type pendingTerminal struct {
	sig     CompletionSignal // non-nil: a completion receipt to publish
	failure *runFailure      // non-nil: a job.error to publish
}

// runningJob is one admitted generation on a concurrent slot (INV-execution-1
// as amended). A capacity-1 slot admits exactly one and carries its identity in
// the legacy singular fields (runningJobID + the per-run scalars below); a
// concurrent slot (the model's max_concurrent_jobs > 1) tracks one of these per
// admitted job and NEVER sets runningJobID (startAdmitted routes the first run
// into this set too). The actor goroutine is still the only writer.
type runningJob struct {
	jobID string
	// priority/runtime/persona are the job's admitted attributes (the per-run
	// scalars of the serial state, carried per job when concurrent).
	priority int
	runtime  string
	persona  string
	// runStartedAt is the run's wall-clock anchor (INV-execution-14), stamped
	// at admission.
	runStartedAt time.Time
	// runCancel cancels this run's generation REQUEST at the backend transport
	// boundary (D1's INV-execution-2/3 amendment), for the two cooperative
	// aborts only.
	runCancel context.CancelFunc
	// runAborted records that a cooperative abort fired for this run (D1).
	runAborted bool
	// cancelledAt is the injected-clock moment this run was cancelled (D1).
	cancelledAt time.Time
	// abortDeadline bounds this run's cooperative-cancel abort wait (the
	// 2026-10-30 wedge fix). Zero = no bound.
	abortDeadline time.Time
	// abortAccepted records this boundary's D2 eligibility (the cancel's abort
	// confirmation landed inside CancelAbortBudget).
	abortAccepted bool
	// deadlineExpired records this run's observed wall-clock expiry
	// (INV-execution-14), sticky for the rest of the run.
	deadlineExpired bool
	// terminal is the run's classified terminal waiting to land (a receipt or
	// a job.error). Nil while the run is in flight or its result is not yet
	// classified; set when completeConcurrent classifies it; cleared when the
	// terminal publishes and the run is dropped. The heartbeat retries any
	// unpublished terminal each tick (fail closed: the durable job truth is
	// never dropped, and a failed receipt never wedges the run).
	terminal *pendingTerminal
	// drainPending records that the run's terminal classified an UNRESOLVED
	// backend request (the 2026-12-05 finding-5 ruling): the abort-wait expired
	// (or the wall-clock deadline fired) while the generation REQUEST was still
	// outstanding at the backend. The terminal publishes (the caller's wait is
	// bounded), but the run STAYS in the set — its capacity is NOT freed and the
	// shared lease is retained — until the request ENDS (a completeEvent for this
	// jobID arrives, the run goroutine returned) or the backend proves it drained.
	// A run with drainPending is never removed by retryRunTerminals on the tick
	// its terminal lands; only the request's own end (or the proven drain) removes
	// it. This is the concurrent twin of the serial floor's rule that a boundary
	// proves quiescence before the lease releases.
	drainPending bool
	// proved records that this run's quiescence proof is positive (the 2026-12-05
	// finding-5 ruling, INV-execution-11): a joined run's TOOL-CALL receipt
	// authorizes a continuation, so it publishes only after the proof is positive
	// (the serial floor's boundary proves quiescence before its receipt). A
	// non-tool receipt and a job.error carry no continuation and never need it.
	proved bool
}

// state is the slot actor's own serial state (INV-execution-1). The actor is
// serial, so these fields are only touched on the actor goroutine.
type state struct {
	card         string
	phase        Phase
	leaseID      string
	runningJobID string
	// running is the set of admitted generations on a CONCURRENT slot (the
	// model's max_concurrent_jobs > 1, INV-execution-1 as amended). Empty on a
	// capacity-1 slot, which carries its single run in the legacy singular
	// fields above (runningJobID + the per-run scalars) so every existing
	// boundary/deadline/cancel path is unchanged for the serial floor.
	running []runningJob
	// heldByPID is the backend child process holding the slot while a job runs
	// (INV-execution-1's held_by_pid), read from the client's PidSource seam at
	// admission and cleared when the job boundary closes. It stays unset for a
	// client without a backend child (a remote slot).
	heldByPID *int
	// leaseAcquired is true from a successful Acquire until the boundary
	// release (INV-execution-1: a generation runs only with its lease).
	leaseAcquired bool
	// leaseRuntime is the runtime the held lease was acquired for: the one to
	// drain first when that lease must end on its proven unload (endLease).
	leaseRuntime string
	// leasePriority is the priority the held lease was admitted with. The
	// arbiter weighs a lease at that priority for as long as it is renewed
	// (INV-queue-4), so only a job of the same priority may ride it.
	leasePriority int
	// leaseExpired records a failed renewal (INV-execution-2): the expiry is
	// checked and acted on at the job boundary only; a running generation is
	// never killed or interrupted mid-flight.
	leaseExpired bool
	// parkUntil/parkPriority/parkJobID are G3's warm-window park (the 300s
	// contention-park semantics — _execution_registry.py:287-293 "keeps the
	// incumbent lease for one such window: long enough to absorb a real
	// burst, short enough that a quiet card returns to elastic P5 work";
	// canaries 30s, render 0): the job boundary HOLDS the lease for the
	// job's persona idle_hold window instead of releasing it. Follow-up work
	// JOINS the held lease (admitOffer's warm join — the per-job
	// acquire/start/release cycle that flipped the model per job is gone),
	// lower-priority work waits the bounded hold out, and the quiet-card
	// release lands at the window's end (or the lease TTL's death criterion,
	// whichever first).
	parkUntil time.Time
	parkJobID string
	// parkFrom is when the park began (the job boundary): the idle clock the
	// same-priority grace measures from.
	parkFrom time.Time
	// yieldArmed records that a renewal reported the arbiter's cooperative
	// yield (INV-execution-20): the next job boundary releases instead of
	// parking, and an already-parked lease releases at the reporting tick.
	// Cleared with the lease (dropLease) and on a fresh acquire.
	yieldArmed bool
	// parkPriority/parkRuntime are the INCUMBENT's admitted priority and
	// served runtime at park time (the warm-join comparison's other side).
	// They are captured when the boundary parks — the new offer's own
	// jobPriority would overwrite it at admission, so comparing against
	// jobPriority compared the arrival with itself and let weaker work join
	// (2026-10-30). The join rule (operator R4, 2026-11-02): same-or-stronger
	// work joins; weaker work joins too when it runs the SAME runtime (the
	// park protects the loaded model, and a same-model job displaces nothing
	// — its KV comes back from RAM); weaker work on a DIFFERENT runtime waits
	// the hold out.
	parkPriority int
	parkRuntime  string
	// jobPersona/jobPriority/jobRuntime are the admitted job's own attributes
	// (recorded at admission): the park window is sized from the persona's
	// idle_hold_secs and the warm join compares the next job against them.
	jobPersona  string
	jobPriority int
	jobRuntime  string
	// runStartedAt is the wall-clock anchor of the running generation
	// (INV-execution-14's deadline measurement), stamped at admission and
	// cleared when the job boundary closes. It is never serialized (the
	// state JSON shape is the frozen contract).
	runStartedAt time.Time
	// deadlineExpired records the observed job wall-clock expiry
	// (INV-execution-14): sticky for the rest of the run — a late success or
	// a cooperative cancellation never erases the deadline outcome.
	deadlineExpired bool
	// runCancel cancels the in-flight generation REQUEST at the backend
	// transport boundary (D1's INV-execution-2/3 amendment). It is called
	// exactly for the two cooperative aborts — the client cancel of the
	// exact job and the wall-clock expiry — and never for a renewal failure
	// or any other observation. Set at the run start, cleared when the job
	// boundary closes.
	runCancel context.CancelFunc
	// runAborted records that a cooperative abort fired for the running job
	// (D1): the abort is the run's LAST real-execution moment (the activity
	// clock anchors there and a late completion never re-anchors), and the
	// abort's own transport error is the typed cancelled outcome, never a
	// run failure.
	runAborted bool
	// cancelledAt is the injected-clock moment the cooperative client cancel
	// was observed (D1: "the grace anchors at the cancellation moment"; D2:
	// the confirmation-budget anchor). Zero when the job was never cancelled.
	cancelledAt time.Time
	// abortDeadline bounds the cooperative-cancel abort wait (the 2026-10-30
	// wedge fix): if the aborted run's completion never arrives (a wedged
	// transport — the live incident where an ESC left the actor "running" a
	// dead job forever, refusing every later offer), stepHeartbeat
	// terminalizes the job conservatively at this instant. Zero = no bound
	// (the D2 acceptance-disabled configuration keeps its exact semantics).
	abortDeadline time.Time
	// abortAccepted records the D2 eligibility of this boundary: the
	// cooperative cancel's abort confirmation (the run's completion) arrived
	// within Options.CancelAbortBudget of the cancel, so the abort may be
	// accepted as the quiescence resolution when the positive proof cannot be
	// obtained. Only ever set on a cancelled job's boundary.
	abortAccepted bool
	// pending is the one open job boundary while quiescing (INV-execution-4).
	pending *boundary
}

// runCount is the number of generations the slot currently admits (INV-
// execution-1 as amended): the serial floor's single run (runningJobID set
// while PhaseRunning) plus any concurrent run set. It is the actor goroutine's
// own count — never read across goroutines.
func (s *state) runCount() int {
	n := len(s.running)
	if s.phase == PhaseRunning && s.runningJobID != "" {
		n++
	}
	return n
}

// dropLease clears every field that only means something while the lease is
// held: the identity, the warm park and an armed yield.
func (s *state) dropLease() {
	s.leaseAcquired = false
	s.leaseID = ""
	s.leaseRuntime = ""
	s.leasePriority = 0
	s.parkUntil = time.Time{}
	s.parkFrom = time.Time{}
	s.parkRuntime = ""
	s.yieldArmed = false
}

// stateJSON is the contract's slot-actor state shape (docs/contracts/execution.md):
//
//	{"card":"<uuid>","slot_id":"card-<uuid>","phase":"idle|acquiring|running|quiescing",
//	 "lease_id":"<uuid>","running_job_id":"...|null","running_job_ids":[...],"held_by_pid":null}
//
// running_job_id is the serial floor's single run (null on a concurrent slot).
// running_job_ids is the CONCURRENT slot's admitted set (INV-execution-1 as
// amended): absent/empty on a capacity-1 slot, which keeps the exact legacy
// shape. Both are additive: the frozen keys (running_job_id, held_by_pid) never
// change meaning, and a consumer that reads only running_job_id still reads the
// serial floor exactly.
type stateJSON struct {
	Card          string   `json:"card"`
	SlotID        string   `json:"slot_id"`
	Phase         string   `json:"phase"`
	LeaseID       string   `json:"lease_id"`
	RunningJobID  *string  `json:"running_job_id"`
	RunningJobIDs []string `json:"running_job_ids,omitempty"`
	HeldByPID     *int     `json:"held_by_pid"`
}

// asJSON renders the current state as the contract's slot-actor state JSON.
// running_job_id is null when no job is running (only RUNNING carries one) and
// held_by_pid is the backend child process holding the slot (null for a client
// without a backend child, and once the job boundary has drained it —
// INV-execution-1). running_job_ids names the concurrent slot's admitted set
// (empty on the serial floor, which keeps the legacy singular shape). The error
// return keeps a serialization failure distinguishable from a valid state: the
// caller publishes an explicit error record, never a fake empty state.
func (s *state) asJSON(slotID string) (string, error) {
	var job *string
	if s.phase == PhaseRunning && s.runningJobID != "" {
		job = &s.runningJobID
	}
	var ids []string
	if len(s.running) > 0 {
		ids = make([]string, 0, len(s.running))
		for _, r := range s.running {
			ids = append(ids, r.jobID)
		}
	}
	b, err := json.Marshal(stateJSON{
		Card:          s.card,
		SlotID:        slotID,
		Phase:         string(s.phase),
		LeaseID:       s.leaseID,
		RunningJobID:  job,
		RunningJobIDs: ids,
		HeldByPID:     s.heldByPID,
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}
