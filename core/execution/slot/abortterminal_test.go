package slot

// The 2026-12-10 17:15 incident's boundary hardening (D1's INV-execution-2/3
// amendment, abortResult): a cooperatively cancelled run's OWN transport
// outcome IS the cancel's outcome and lands the typed cancelled terminal —
// never `result_invalid`.
//
// The incident: a generating run's request was dropped at the backend
// transport boundary; the transport answered an empty body, which
// ParseCompletion names as an incomplete (`unfinished=false` — the cut's
// artifact). The old abortResult accepted only an UNFINISHED incomplete, so
// the abort's own artifact fell into the failure branch and the run
// terminalized `result_invalid` — the cancel observation was discarded by the
// failure branch. The fix accepts every incomplete the abort cut before the
// backend answered as the abort's outcome, while a REAL typed backend failure
// that raced the cancel keeps its own error terminal (INV-execution-5: the
// cancel observation never reclassifies a failed run).
//
// The empty-body test FAILS on the old read (mutation-proven); the contrast
// test guards the fix against over-correction.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// abortClient is a remote-slot client whose generation blocks until the run's
// context is done (the cooperative abort drops the generation REQUEST at the
// transport boundary) and then returns the afterAbort result — the transport
// answer the test pins. It implements no optional capability (no ServedIdentity,
// no RuntimeSet): the remote slot serves exactly its Key.
type abortClient struct {
	afterAbort func() ClientResult
}

func (c *abortClient) Key() string                    { return "remote-abort" }
func (c *abortClient) Card() string                   { return "" }
func (c *abortClient) Readiness(context.Context) bool { return true }
func (c *abortClient) Release() (DrainProof, error)   { return DrainProof{Proven: true}, nil }

func (c *abortClient) Complete(ctx context.Context, _ string, _ json.RawMessage, _ string) (ClientResult, error) {
	<-ctx.Done()
	return c.afterAbort(), nil
}

// abortSelector resolves the persona binding to the client's own runtime key
// (a remote slot serves exactly its Key — servesRuntime's non-RuntimeSet rule).
type abortSelector struct{}

func (abortSelector) Select(string, string) (string, bool) { return "remote-abort", true }

// abortFailureRec is one recorded job.error (the Failing seam's call).
type abortFailureRec struct {
	jobID, code, msg string
}

// abortRig drives one serial-floor actor and records the boundary's durable
// outcomes: the completion receipts (Completing) and the job.errors (Failing),
// plus the offer acks.
type abortRig struct {
	a  *Actor
	st *state

	mu        sync.Mutex
	completed []CompletionSignal
	failed    []abortFailureRec
	acks      []wire.OfferAck
}

func newAbortRig(t *testing.T, afterAbort func() ClientResult) *abortRig {
	t.Helper()
	r := &abortRig{}
	cl := &abortClient{afterAbort: afterAbort}
	start := time.Unix(1_800_000_000, 0)
	a, err := New("slot-a", "", cl, Options{
		Heartbeat: time.Second,
		Now:       func() time.Time { return start },
		Log:       func(DeadlineNotice) {},
		Activity:  func(ActivityNotice) {},
		AbortLog:  func(AbortNotice) {},
		OfferAck: func(k wire.OfferAck) {
			r.mu.Lock()
			r.acks = append(r.acks, k)
			r.mu.Unlock()
		},
		CancelAck: func(wire.CancelAck) {},
		StateOut:  func(string) {},
		Select:    abortSelector{},
		Quiescence: func(string) (QuiescenceProof, error) {
			return QuiescenceProof{Quiescent: true, IdleSlots: []string{"slot-a"}}, nil
		},
		Completing: func(_ string, sig CompletionSignal) error {
			r.mu.Lock()
			r.completed = append(r.completed, sig)
			r.mu.Unlock()
			return nil
		},
		Failing: func(jobID, code, msg, incidentID string) error {
			r.mu.Lock()
			r.failed = append(r.failed, abortFailureRec{jobID, code, msg})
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

// admit steps one offer and requires it admitted onto the serial floor.
func (r *abortRig) admit(t *testing.T, jobID string) {
	t.Helper()
	r.a.step(r.st, offerOf(wire.Dispatched{JobID: jobID, Persona: "pa", Priority: 1}))
	if r.st.phase != PhaseRunning || r.st.runningJobID != jobID {
		t.Fatalf("phase %s running %q, want running %q after the offer", r.st.phase, r.st.runningJobID, jobID)
	}
}

// cancelAbort steps the cooperative cancel of the running job (the operator's
// ESC: the peer-EOF observation that drops the generation REQUEST at the
// backend transport boundary).
func (r *abortRig) cancelAbort(t *testing.T, jobID string) {
	t.Helper()
	r.a.step(r.st, cancelEvent{jobID: jobID})
	if !r.a.wasCancelled || !r.st.runAborted {
		t.Fatal("the cooperative cancel must mark the run aborted (wasCancelled + runAborted)")
	}
}

// landCompletion reads the run goroutine's result and steps it through the
// boundary (the aborted run's transport answer).
func (r *abortRig) landCompletion(t *testing.T, jobID string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-r.a.events:
			ce, ok := ev.(completeEvent)
			if !ok || ce.jobID != jobID {
				continue
			}
			r.a.step(r.st, ce)
			return
		case <-deadline:
			t.Fatalf("the aborted run posted no completion for %s", jobID)
		}
	}
}

func (r *abortRig) outcomes(t *testing.T) (completed []CompletionSignal, failed []abortFailureRec) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]CompletionSignal(nil), r.completed...), append([]abortFailureRec(nil), r.failed...)
}

// TestAbortedEmptyBodyLandsTheTypedCancelledTerminal is the incident's shape:
// the cooperative cancel dropped the generation REQUEST, the transport answered
// an EMPTY body — ParseCompletion's named incomplete (unfinished=false, the
// cut's artifact, not a run failure). The aborted run must land the typed
// cancelled terminal, never `result_invalid`. FAILS on the old abortResult
// (which accepted only an UNFINISHED incomplete and dropped the cancel).
func TestAbortedEmptyBodyLandsTheTypedCancelledTerminal(t *testing.T) {
	t.Parallel()
	r := newAbortRig(t, func() ClientResult {
		// The incident's transport outcome: an empty body.
		return ParseCompletion(nil)
	})
	r.admit(t, "async-v1-incident")
	r.cancelAbort(t, "async-v1-incident")
	r.landCompletion(t, "async-v1-incident")

	completed, failed := r.outcomes(t)
	if len(failed) != 0 {
		t.Fatalf("the aborted run terminalized as %v, want the typed cancelled terminal (never result_invalid)", failed)
	}
	if len(completed) != 1 {
		t.Fatalf("completion receipts = %d, want exactly 1", len(completed))
	}
	if completed[0].Status != wire.ResultStatusCancelled {
		t.Fatalf("terminal status = %q, want %q", completed[0].Status, wire.ResultStatusCancelled)
	}
	if completed[0].ToolFollowup {
		t.Fatal("a cancelled completion must report no continuation opportunity")
	}
	if r.st.phase != PhaseIdle {
		t.Fatalf("phase = %s after the boundary, want idle", r.st.phase)
	}
}

// TestAbortedPartialCompletionLandsTheTypedCancelledTerminal: the classic
// abort shape — a parsed body the abort cut before the backend ended the turn
// (no finish reason). It was already the abort's outcome (unfinished=true);
// the guard pins it against regression.
func TestAbortedPartialCompletionLandsTheTypedCancelledTerminal(t *testing.T) {
	t.Parallel()
	r := newAbortRig(t, func() ClientResult {
		return ParseCompletion([]byte(`{"choices":[{"message":{"content":"partial"},"finish_reason":""}]}`))
	})
	r.admit(t, "async-v1-partial")
	r.cancelAbort(t, "async-v1-partial")
	r.landCompletion(t, "async-v1-partial")

	completed, failed := r.outcomes(t)
	if len(failed) != 0 {
		t.Fatalf("the aborted run terminalized as %v, want the typed cancelled terminal", failed)
	}
	if len(completed) != 1 || completed[0].Status != wire.ResultStatusCancelled {
		t.Fatalf("terminal = %v, want exactly one cancelled receipt", completed)
	}
}

// TestAbortTransportErrorLandsTheTypedCancelledTerminal: the abort's own
// transport error (the exact context-cancellation error of the aborted
// request) is the typed cancelled outcome, never a run failure.
func TestAbortTransportErrorLandsTheTypedCancelledTerminal(t *testing.T) {
	t.Parallel()
	r := newAbortRig(t, func() ClientResult {
		return ClientResult{Err: context.Canceled}
	})
	r.admit(t, "async-v1-ctxcancel")
	r.cancelAbort(t, "async-v1-ctxcancel")
	r.landCompletion(t, "async-v1-ctxcancel")

	completed, failed := r.outcomes(t)
	if len(failed) != 0 {
		t.Fatalf("the aborted run terminalized as %v, want the typed cancelled terminal", failed)
	}
	if len(completed) != 1 || completed[0].Status != wire.ResultStatusCancelled {
		t.Fatalf("terminal = %v, want exactly one cancelled receipt", completed)
	}
}

// TestRealFailureRacingTheCancelKeepsItsErrorTerminal pins INV-execution-5: a
// REAL typed backend failure that raced the cancel (a capacity refusal the
// decode owner classified) is NOT the abort's outcome and keeps its own
// run_failed terminal — the cancel observation never reclassifies a failed
// run. This guards the abortResult fix against over-correction.
func TestRealFailureRacingTheCancelKeepsItsErrorTerminal(t *testing.T) {
	t.Parallel()
	r := newAbortRig(t, func() ClientResult {
		return ClientResult{Err: NewRunError(ClassHard, wire.CodeContextLength, "measured capacity overflow")}
	})
	r.admit(t, "async-v1-capacity")
	r.cancelAbort(t, "async-v1-capacity")
	r.landCompletion(t, "async-v1-capacity")

	completed, failed := r.outcomes(t)
	if len(completed) != 0 {
		t.Fatalf("a typed failure that raced the cancel must not publish a completion receipt, got %v", completed)
	}
	if len(failed) != 1 {
		t.Fatalf("job.errors = %d, want exactly 1", len(failed))
	}
	if failed[0].code != wire.CodeContextLength {
		t.Fatalf("failure code = %q, want %q (the typed failure keeps its own terminal)", failed[0].code, wire.CodeContextLength)
	}
	if r.st.phase != PhaseIdle {
		t.Fatalf("phase = %s after the boundary, want idle", r.st.phase)
	}
}
