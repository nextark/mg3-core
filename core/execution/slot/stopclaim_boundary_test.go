package slot

// The boundary's no-park guard (the queue-fixes design note, part 2b): a FAILED run whose failure
// carries the arbiter stop's grant identity (L337's IncidentID — only ever set
// while the arbiter's stop is in flight) never parks its lease at the job
// boundary — it releases outright. The run the stop interrupted is over, and a
// claim parked past the stop outlives it to the dead-reap while the stop was
// made for. A PLAIN failed run (empty id, no yield) keeps the D5 warm-park —
// the standing lease outliving the job is the law (releasejob_test.go's D5).
//
// The arbiter's own stop record + job-terminal release (the arbiter half) is
// pinned in core/control/arbiter/stopclaim_test.go; this file pins the boundary
// half: the actor ends the stopped unit's lease at its own boundary.
//
// Controlled clocks only; hermetic per test; t.Parallel() safe.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// stopParkClient serves its resident and answers Complete with a pinned result
// per job (Err set = a failed run the boundary must terminalize).
type stopParkClient struct {
	mu  sync.Mutex
	res map[string]ClientResult
}

func (c *stopParkClient) Key() string                    { return "resident" }
func (c *stopParkClient) Card() string                   { return "card-sp" }
func (c *stopParkClient) Readiness(context.Context) bool { return true }
func (c *stopParkClient) Release() (DrainProof, error)   { return DrainProof{Proven: true}, nil }
func (c *stopParkClient) Serves(k string) bool           { return k == "resident" }

func (c *stopParkClient) Complete(_ context.Context, jobID string, _ json.RawMessage, _ string) (ClientResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if res, ok := c.res[jobID]; ok {
		return res, nil
	}
	return ClientResult{Payload: json.RawMessage(`{"ok":true}`)}, nil
}

// stopParkSelector resolves the persona binding to the client's own runtime.
type stopParkSelector struct{}

func (stopParkSelector) Select(string, string) (string, bool) { return "resident", true }

// stopParkLease grants every acquire and answers renewals with renewal (the
// held-lease shape the boundary's park branch requires).
type stopParkLease struct{ releases int }

func (l *stopParkLease) Acquire(string, int, json.RawMessage) (LeaseOutcome, error) {
	return LeaseOutcome{Outcome: wire.OfferOutcomeAccepted, LeaseID: "lease-sp"}, nil
}
func (l *stopParkLease) Renew(string) Renewal { return Renewal{Held: true} }
func (l *stopParkLease) Release(string) error { l.releases++; return nil }

// stopParkRig drives one actor with a 300 s idle-hold persona (the warm-park
// window) and records the boundary's job.errors.
type stopParkRig struct {
	a  *Actor
	st *state

	mu     sync.Mutex
	failed []runFailure
}

func newStopParkRig(t *testing.T, res map[string]ClientResult) *stopParkRig {
	t.Helper()
	r := &stopParkRig{}
	start := time.Unix(1_800_000_000, 0)
	a, err := New("slot-sp", "card-sp", &stopParkClient{res: res}, Options{
		Lease:       &stopParkLease{},
		IdleHoldFor: func(string) time.Duration { return 300 * time.Second },
		Heartbeat:   time.Second,
		Now:         func() time.Time { return start },
		Log:         func(DeadlineNotice) {},
		Activity:    func(ActivityNotice) {},
		AbortLog:    func(AbortNotice) {},
		OfferAck:    func(wire.OfferAck) {},
		CancelAck:   func(wire.CancelAck) {},
		StateOut:    func(string) {},
		Select:      stopParkSelector{},
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-sp"}}, nil
		},
		Completing: func(string, CompletionSignal) error { return nil },
		Failing: func(jobID, code, msg, incidentID string) error {
			r.mu.Lock()
			r.failed = append(r.failed, runFailure{code: code, msg: msg, incidentID: incidentID})
			r.mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.a, r.st = a, &state{card: "card-sp", phase: PhaseIdle}
	return r
}

// landCompletion reads the run goroutine's result and steps it through the
// boundary, bounding every read by the deadline.
func (r *stopParkRig) landCompletion(t *testing.T, jobID string) {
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
			r.a.step(r.st, ce)
		case <-deadline:
			t.Fatalf("the run posted no completion for %s", jobID)
		}
	}
}

// TestAFailedRunWithTheStopIdentityDoesNotPark: the failed run carrying the
// arbiter stop's grant identity ends its lease at the boundary (no park) — the
// claim does not outlive the stop to the dead-reap.
func TestAFailedRunWithTheStopIdentityDoesNotPark(t *testing.T) {
	t.Parallel()
	const incident = "stop-grant-l52"
	r := newStopParkRig(t, map[string]ClientResult{
		"job-stopped": {Err: RunErrorf(ClassTransient, RunFailedCode, "the arbiter stopped this unit", incident)},
	})
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-stopped", Persona: "pa", Priority: 3}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != "job-stopped" {
		t.Fatalf("phase %s running %q, want running job-stopped", r.st.phase, r.st.runningJobID)
	}
	r.landCompletion(t, "job-stopped")

	// The boundary terminalized the run with its identity intact...
	if len(r.failed) != 1 || r.failed[0].incidentID != incident {
		t.Fatalf("boundary failure = %+v, want the stop identity carried", r.failed)
	}
	// ...and released the lease instead of parking it: the park window did not
	// stand, and the lease is gone.
	if !r.st.parkUntil.IsZero() {
		t.Fatalf("a failed run carrying the stop identity must not park: parkUntil=%v", r.st.parkUntil)
	}
	if r.st.leaseAcquired {
		t.Fatalf("a failed run carrying the stop identity must release its lease at the boundary")
	}
}

// TestAPlainFailedRunKeepsItsWarmPark: the D5 negative — a failed run whose
// failure carries NO arbiter stop identity (and no armed yield) keeps its warm-
// park standing lease. The fix keys on the arbiter's own stop, never on "run
// failed" alone.
func TestAPlainFailedRunKeepsItsWarmPark(t *testing.T) {
	t.Parallel()
	r := newStopParkRig(t, map[string]ClientResult{
		"job-plain": {Err: RunErrorf(ClassTransient, RunFailedCode, "a genuine mid-run death", "")},
	})
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: "job-plain", Persona: "pa", Priority: 3}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != "job-plain" {
		t.Fatalf("phase %s running %q, want running job-plain", r.st.phase, r.st.runningJobID)
	}
	r.landCompletion(t, "job-plain")

	// The boundary terminalized the run with the EMPTY identity (the
	// unknown-cause shape)...
	if len(r.failed) != 1 || r.failed[0].incidentID != "" {
		t.Fatalf("boundary failure = %+v, want the empty identity", r.failed)
	}
	// ...and PARKED its lease (D5's warm-park law): the standing lease outlives
	// the plain failed run for the persona's idle-hold window.
	if r.st.parkUntil.IsZero() {
		t.Fatalf("a plain failed run with no arbiter stop must keep its warm-park lease (D5)")
	}
	if !r.st.leaseAcquired {
		t.Fatalf("a plain failed run with no arbiter stop must keep holding its lease")
	}
}
