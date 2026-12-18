package slot

// The incident identity's BOUNDARY half (the queue-fixes design note): the run boundary
// carries a typed RunError's interruption identity (RunError.IncidentID — the
// lifecycle's racing-completion stop-grant ID) through the failure branch of
// BOTH publish sites into the Failing seam, where the plane wraps it into the
// wire.Err the gateway forwards to the queue:
//
//   - the serial floor's open boundary (stepComplete -> advanceBoundary);
//   - the concurrent slot's run set (completeConcurrent -> retryRunTerminals).
//
// The correctness boundary is the empty side too: a failure with NO identity
// (the generic no-retained-result fallback, a deadline) publishes EMPTY — the
// queue's unknown-cause shape — and the deadline terminal never carries a
// guessed id.
//
// The rig is the abortRig shape (a client whose Complete returns the pinned
// result, a Failing recorder, a positive quiescence proof) on a controlled
// clock; no wall time.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// incidentFailureClient answers Complete per pinned job result — the shape
// the run paths hand to the boundary (res.Err set = a failed run). A job
// without a pinned result answers an empty one (the generic fallback).
type incidentFailureClient struct {
	mu  sync.Mutex
	res map[string]ClientResult
}

func (c *incidentFailureClient) Key() string                    { return "remote-incident" }
func (c *incidentFailureClient) Card() string                   { return "" }
func (c *incidentFailureClient) Readiness(context.Context) bool { return true }
func (c *incidentFailureClient) Release() (DrainProof, error)   { return DrainProof{Proven: true}, nil }

func (c *incidentFailureClient) Complete(_ context.Context, jobID string, _ json.RawMessage, _ string) (ClientResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if res, ok := c.res[jobID]; ok {
		return res, nil
	}
	return ClientResult{}, nil
}

// incidentSelector resolves the persona binding to the client's own runtime.
type incidentSelector struct{}

func (incidentSelector) Select(string, string) (string, bool) { return "remote-incident", true }

// incidentFailureRec is one recorded job.error (the Failing seam's call): the
// four values the boundary published, the identity included.
type incidentFailureRec struct {
	jobID, code, msg, incidentID string
}

// incidentRig drives one actor over the pinned client and records the
// boundary's job.errors (the Failing seam). capacity nil reads the serial
// floor; a function returns the concurrent capacity (the run set).
type incidentRig struct {
	a  *Actor
	st *state

	mu     sync.Mutex
	failed []incidentFailureRec
}

func newIncidentRig(t *testing.T, res map[string]ClientResult, capacity func(string) int) *incidentRig {
	t.Helper()
	r := &incidentRig{}
	cl := &incidentFailureClient{res: res}
	start := time.Unix(1_800_000_000, 0)
	a, err := New("slot-incident", "", cl, Options{
		Heartbeat: time.Second,
		Now:       func() time.Time { return start },
		Log:       func(DeadlineNotice) {},
		Activity:  func(ActivityNotice) {},
		AbortLog:  func(AbortNotice) {},
		OfferAck:  func(wire.OfferAck) {},
		CancelAck: func(wire.CancelAck) {},
		StateOut:  func(string) {},
		Select:    incidentSelector{},
		Capacity:  capacity,
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-incident"}}, nil
		},
		Completing: func(string, CompletionSignal) error { return nil },
		Failing: func(jobID, code, msg, incidentID string) error {
			r.mu.Lock()
			r.failed = append(r.failed, incidentFailureRec{jobID, code, msg, incidentID})
			r.mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.a, r.st = a, &state{card: "", phase: PhaseIdle}
	return r
}

// failures records what the boundary published (the Failing seam's calls).
func (r *incidentRig) failures() []incidentFailureRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]incidentFailureRec(nil), r.failed...)
}

// landCompletion reads the run goroutine's result and steps it through the
// boundary (the same handoff the actor's event loop makes), bounding every
// read by the deadline.
func (r *incidentRig) landCompletion(t *testing.T, jobID string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-r.a.events:
			ce, ok := ev.(completeEvent)
			if !ok {
				continue
			}
			if ce.jobID == jobID {
				r.a.step(r.st, ce)
				return
			}
			// A peer run's completion: step it too (the actor's event loop
			// does the same — every completeEvent lands).
			r.a.step(r.st, ce)
		case <-deadline:
			t.Fatalf("the run posted no completion for %s", jobID)
		}
	}
}

// TestSerialBoundaryCarriesTheIncidentIDIntoTheFailingSeam: the serial floor's
// failed run (a typed RunError carrying the stop grant's id) terminalizes
// through stepComplete -> advanceBoundary with its identity intact — the
// boundary publishes the interruption identity, never drops it.
func TestSerialBoundaryCarriesTheIncidentIDIntoTheFailingSeam(t *testing.T) {
	t.Parallel()
	const incident = "stop-grant-boundary-serial"
	r := newIncidentRig(t, map[string]ClientResult{
		"job-serial": {Err: RunErrorf(ClassTransient, RunFailedCode, "backend is stopped or an arbiter stop is in progress", incident)},
	}, nil)
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-serial", Persona: "pa", Priority: 1}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != "job-serial" {
		t.Fatalf("phase %s running %q, want running job-serial", r.st.phase, r.st.runningJobID)
	}
	r.landCompletion(t, "job-serial")
	failed := r.failures()
	if len(failed) != 1 {
		t.Fatalf("job.errors = %v, want exactly one", failed)
	}
	if failed[0].jobID != "job-serial" || failed[0].code != RunFailedCode {
		t.Fatalf("recorded terminal = %+v, want job-serial/%s", failed[0], RunFailedCode)
	}
	if failed[0].incidentID != incident {
		t.Fatalf("incident id = %q, want %q (the typed RunError's identity rides the boundary)", failed[0].incidentID, incident)
	}
}

// TestConcurrentBoundaryCarriesTheIncidentIDIntoTheFailingSeam: the concurrent
// slot's failed run (the same typed RunError) lands through
// completeConcurrent -> retryRunTerminals with its identity intact — both
// publish sites, one contract.
func TestConcurrentBoundaryCarriesTheIncidentIDIntoTheFailingSeam(t *testing.T) {
	t.Parallel()
	const incident = "stop-grant-boundary-conc"
	r := newIncidentRig(t, map[string]ClientResult{
		"job-floor": {Err: RunErrorf(ClassTransient, RunFailedCode, "backend is stopped or an arbiter stop is in progress", incident)},
		"job-conc":  {Err: RunErrorf(ClassTransient, RunFailedCode, "backend is stopped or an arbiter stop is in progress", incident)},
	}, func(string) int { return 4 })
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-floor", Persona: "pa", Priority: 3}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != "job-floor" {
		t.Fatalf("phase %s running %q, want running job-floor", r.st.phase, r.st.runningJobID)
	}
	// The second offer joins the run set through startConcurrent WHILE the
	// first run is still in flight (the concurrent slot's shape: the join
	// rides the held lease at the same priority — the admission's join gates).
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-conc", Persona: "pa", Priority: 3}))
	if len(r.st.running) != 1 || r.st.running[0].jobID != "job-conc" {
		t.Fatalf("run set = %+v, want the second offer joined", r.st.running)
	}
	// The completions land through the actor's event loop. The joined run's
	// completion publishes through retryRunTerminals (the run set's terminal);
	// the floor's completion publishes through advanceBoundary (the serial
	// path — the run set is now empty, so the final boundary closes the slot).
	// The rig steps every completeEvent as the actor's loop does.
	r.landCompletion(t, "job-conc")
	r.landCompletion(t, "job-floor")
	r.a.step(r.st, heartbeatEvent{})
	failed := r.failures()
	if len(failed) != 2 {
		t.Fatalf("job.errors = %v, want the floor's and the joined run's", failed)
	}
	var conc *incidentFailureRec
	for i := range failed {
		if failed[i].jobID == "job-conc" {
			conc = &failed[i]
		}
	}
	if conc == nil {
		t.Fatalf("no terminal for the joined run: %v", failed)
	}
	if conc.incidentID != incident {
		t.Fatalf("incident id = %q, want %q (the concurrent publish site carries the identity too)", conc.incidentID, incident)
	}
}

// TestBoundaryFailureWithoutAnIdentityPublishesEmpty: the correctness
// boundary's empty side — a failed run whose typed error carries NO identity
// (the generic no-retained-result fallback) publishes an EMPTY incident id:
// the queue's unknown-cause shape, never a guessed id.
func TestBoundaryFailureWithoutAnIdentityPublishesEmpty(t *testing.T) {
	t.Parallel()
	r := newIncidentRig(t, map[string]ClientResult{}, nil) // no payload, no error: the generic fallback
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-plain", Persona: "pa", Priority: 1}))
	r.landCompletion(t, "job-plain")
	failed := r.failures()
	if len(failed) != 1 {
		t.Fatalf("job.errors = %v, want exactly one", failed)
	}
	if failed[0].incidentID != "" {
		t.Fatalf("incident id = %q, want empty (no identity: the unknown-cause shape)", failed[0].incidentID)
	}
}

// TestDeadlineBoundaryFailureCarriesNoIncidentID: the deadline terminal is a
// wall-clock outcome, not an arbiter stop — deadlineFailure's runFailure
// carries NO identity field and the boundary publishes the EMPTY shape. The
// rig runs with a tiny wall clock so the deadline fires at the boundary; the
// client's result is irrelevant (the typed deadline outcome replaces it).
func TestDeadlineBoundaryFailureCarriesNoIncidentID(t *testing.T) {
	t.Parallel()
	r := newIncidentRig(t, map[string]ClientResult{
		"job-deadline": {Payload: json.RawMessage(`{"ok":true}`)},
	}, nil)
	// A tiny wall clock: the run anchors at the rig's start; the completion
	// lands one second later (the controlled clock moves past the bound) and
	// the boundary terminal-types the run as the deadline.
	start := time.Unix(1_800_000_000, 0)
	clock := start
	r.a.wallClock = 500 * time.Millisecond
	r.a.nowFn = func() time.Time { return clock }
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-deadline", Persona: "pa", Priority: 1}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != "job-deadline" {
		t.Fatalf("phase %s running %q, want running job-deadline", r.st.phase, r.st.runningJobID)
	}
	clock = start.Add(time.Second) // past the bound at the boundary
	r.landCompletion(t, "job-deadline")
	failed := r.failures()
	if len(failed) != 1 {
		t.Fatalf("job.errors = %v, want exactly one", failed)
	}
	if failed[0].code != wire.CodeJobWallClockExceeded {
		t.Fatalf("code = %q, want %q (the sticky deadline outcome)", failed[0].code, wire.CodeJobWallClockExceeded)
	}
	if failed[0].incidentID != "" {
		t.Fatalf("incident id = %q, want empty (a wall-clock deadline is not an arbiter stop)", failed[0].incidentID)
	}
}
