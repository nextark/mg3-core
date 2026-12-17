package slot

// The slot.state report's attempt-scoped reconcile evidence (review
// 2026-12-11 blocker 2, CORE_REQUESTS 2026-12-11 L322). The actor's emit carries
// three additive fields: the monotonic Revision (the freshness guard), the Epoch
// (the old-incarnation guard) and the DepartedJobID of the attempt that just
// ended (the departed-attempt identity the control terminalizes).
//
// These tests pin the emit at the actor's authoritative boundary: the revision
// advances on every emit; the epoch rides every report; a run's departure is
// reported ONCE as DepartedJobID (the next report after the run ends names the
// attempt), and a pure idle with no departure reports none (the control's
// reconcile is then a no-op — never entry-empty permission).

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/nextark/mg3-core/core/wire"
)

// slotStateRecorder captures the typed slot.state reports the actor emits.
type slotStateRecorder struct {
	mu  sync.Mutex
	sts []wire.SlotState
}

func (r *slotStateRecorder) sink(st wire.SlotState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sts = append(r.sts, st)
}

func (r *slotStateRecorder) all() []wire.SlotState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wire.SlotState(nil), r.sts...)
}

// slotStateClient is a remote (lease-free) execution client: always ready, its
// Complete posts the run's result through the actor's Completing seam.
type slotStateClient struct{}

func (slotStateClient) Key() string                    { return "remote-t" }
func (slotStateClient) Card() string                   { return "" }
func (slotStateClient) Readiness(context.Context) bool { return true }
func (slotStateClient) Complete(context.Context, string, json.RawMessage, string) (ClientResult, error) {
	return ClientResult{Payload: json.RawMessage(`{"ok":true}`)}, nil
}
func (slotStateClient) Release() (DrainProof, error) { return DrainProof{Proven: true}, nil }

// TestSlotStateCarriesRevisionEpochAndDepartedAttempt pins the three additive
// fields at the emit boundary: the revision advances monotonically, the epoch
// rides every report, and a run's departure is reported ONCE as DepartedJobID on
// the report after the run ends (the attempt the control terminalizes). A pure
// idle with no departure reports no DepartedJobID.
func TestSlotStateCarriesRevisionEpochAndDepartedAttempt(t *testing.T) {
	t.Parallel()
	rec := &slotStateRecorder{}
	opts := wakeOptions(&wakeStateRecorder{}, make(chan wire.OfferAck, 8))
	opts.StateSink = rec.sink
	opts.ControlEpoch = "exec-epoch-1"
	// A valid quiescence proof (the boundary advances to idle only on a positive
	// proof — INV-execution-4; the wake fixture's "unused" error fails closed).
	opts.Quiescence = func(string) (QuiescenceProof, error) {
		return QuiescenceProof{Quiescent: true, IdleSlots: []string{"s"}}, nil
	}
	a, err := New("s", "", slotStateClient{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "", phase: PhaseIdle}

	// An initial idle report: no departure (the slot never ran).
	a.emit(st)
	sts := rec.all()
	if len(sts) != 1 {
		t.Fatalf("reports = %d, want 1 after the first emit", len(sts))
	}
	if sts[0].DepartedJobID != "" {
		t.Fatalf("first report departed = %q, want empty (a pure idle has no departure)", sts[0].DepartedJobID)
	}
	if sts[0].Epoch != "exec-epoch-1" {
		t.Fatalf("first report epoch = %q, want exec-epoch-1", sts[0].Epoch)
	}
	if sts[0].Revision == 0 {
		t.Fatalf("first report revision = 0, want a monotonic positive revision")
	}
	firstRev := sts[0].Revision

	// Admit + run + complete a job: the run's departure is reported on the report
	// after the run ends. Drive the serial floor through step (the wake/abort idiom).
	a.step(st, offerOf(wire.Dispatched{JobID: "j1", Persona: "pa", Priority: 3}))
	if st.phase != PhaseRunning || st.runningJobID != "j1" {
		t.Fatalf("phase %s running %q, want running j1 after the offer", st.phase, st.runningJobID)
	}
	// The running report carries the job and NO departure yet (the run is live).
	sts = rec.all()
	last := sts[len(sts)-1]
	if last.JobID != "j1" {
		t.Fatalf("running report job = %q, want j1", last.JobID)
	}
	if last.DepartedJobID != "" {
		t.Fatalf("running report departed = %q, want empty (the run is still live)", last.DepartedJobID)
	}
	if last.Revision <= firstRev {
		t.Fatalf("running report revision %d did not advance past %d", last.Revision, firstRev)
	}

	// Land the completion: the run's boundary opens, publishes and goes idle. The
	// departure (j1) is reported on the report after the run ends.
	a.step(st, completeEvent{jobID: "j1", res: ClientResult{Payload: json.RawMessage(`{"ok":true}`)}})
	sts = rec.all()
	var sawDeparted bool
	var lastRev uint64
	for _, s := range sts {
		lastRev = s.Revision
		if s.DepartedJobID == "j1" {
			sawDeparted = true
		}
	}
	if !sawDeparted {
		t.Fatalf("no report carried DepartedJobID=j1 after the run ended; reports = %+v", sts)
	}
	// The departure is reported ONCE: a later idle report carries none.
	// (The next emit after the departure clears it.)
	a.emit(st)
	sts = rec.all()
	after := sts[len(sts)-1]
	if after.DepartedJobID != "" {
		t.Fatalf("post-departure report departed = %q, want empty (reported once)", after.DepartedJobID)
	}
	if after.Revision <= lastRev {
		t.Fatalf("post-departure revision %d did not advance past %d", after.Revision, lastRev)
	}
}

// TestSlotStateRevisionIsMonotonicAcrossEmits pins the freshness guard: every
// emit advances the revision, so the control's staleness check (ignore a report
// whose revision does not advance) never rejects a fresh report.
func TestSlotStateRevisionIsMonotonicAcrossEmits(t *testing.T) {
	t.Parallel()
	rec := &slotStateRecorder{}
	opts := wakeOptions(&wakeStateRecorder{}, make(chan wire.OfferAck, 8))
	opts.StateSink = rec.sink
	a, err := New("s", "", slotStateClient{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "", phase: PhaseIdle}
	var prev uint64
	for i := 0; i < 5; i++ {
		a.emit(st)
	}
	sts := rec.all()
	if len(sts) != 5 {
		t.Fatalf("reports = %d, want 5", len(sts))
	}
	for i, s := range sts {
		if s.Revision <= prev {
			t.Fatalf("report %d revision %d did not advance past %d", i, s.Revision, prev)
		}
		prev = s.Revision
	}
}

// TestSlotStateWithoutControlEpochReportsNoEpoch pins the legacy fallback: an
// actor with no ControlEpoch reports an empty epoch (the control's epoch guard
// is inert — the legacy behavior).
func TestSlotStateWithoutControlEpochReportsNoEpoch(t *testing.T) {
	t.Parallel()
	rec := &slotStateRecorder{}
	opts := wakeOptions(&wakeStateRecorder{}, make(chan wire.OfferAck, 8))
	opts.StateSink = rec.sink
	// No ControlEpoch set.
	a, err := New("s", "", slotStateClient{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	st := &state{card: "", phase: PhaseIdle}
	a.emit(st)
	sts := rec.all()
	if len(sts) != 1 {
		t.Fatalf("reports = %d, want 1", len(sts))
	}
	if sts[0].Epoch != "" {
		t.Fatalf("epoch = %q, want empty (no ControlEpoch configured)", sts[0].Epoch)
	}
}
