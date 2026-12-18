package gateway

// The incident identity's gateway pass-through (the queue-fixes design note):
// the execution side's wire.Err carries
// the arbiter stop-grant ID (IncidentID) when the run's failure WAS an in-flight
// stop; the listener's Err branch forwards it VERBATIM to the queue's Fail
// (the variadic incidentID). The identity is opaque data (INV-config-5): never
// sniffed from the message, never interpreted or logged here — it rides the
// terminal untouched, and an empty id is the valid unknown-cause shape that
// decodes exactly as before.
//
// The pass-through is pinned at the seam's OWN boundary: the Err frame decodes
// (the incident_id field rides the wire shape) and the queue's Fail receives
// the identity. The queue-side absorption matrix is the queue package's own
// proof (queue/entrybreaker_incident_test.go) — this test does not duplicate it.

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// TestWireErrIncidentIDPassesThroughTheListenerToTheQueue: a job.error frame
// carrying the incident identity routes through the listener's Err branch and
// terminalizes the row with the frame's code and message — the identity is
// opaque pass-through data and never changes the terminal's shape. The
// frame's incident_id field must survive the wire decode (the additive field
// an old peer never sends decodes exactly as before: the empty case).
func TestWireErrIncidentIDPassesThroughTheListenerToTheQueue(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	jobID, _ := f.runningJob(false)

	const incident = "stop-grant-gateway-001"
	errFrame := frameOf(t, wire.EventError, wire.Err{
		JobID: jobID, Code: wire.CodeRunFailed, Msg: "backend is stopped or an arbiter stop is in progress",
		At: float64(f.clk.now.Unix()), IncidentID: incident,
	})
	if err := f.sl.routeFrame(errFrame); err != nil {
		t.Fatalf("routeFrame(job.error with incident): %v", err)
	}
	j, err := f.q.Get(jobID)
	if err != nil {
		t.Fatalf("Get after the terminal: %v", err)
	}
	if j.Status != queue.StatusError {
		t.Fatalf("row status = %s, want error", j.Status)
	}
	// The terminal carries the frame's code and message verbatim — the
	// identity never rewrites the terminal's shape (opaque data).
	if want := wire.CodeRunFailed + ":" + "backend is stopped or an arbiter stop is in progress"; j.Error != want {
		t.Fatalf("row error = %q, want %q", j.Error, want)
	}
}

// TestWireErrWithoutAnIncidentIDDecodesAsBefore: the additive field's
// missing-is-valid discipline — a frame that carries NO incident_id (a peer
// from before the field, or a failure with no identifiable incident) decodes
// exactly as before and terminalizes the same way: the empty id is the valid
// unknown-cause shape, never an error.
func TestWireErrWithoutAnIncidentIDDecodesAsBefore(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	jobID, _ := f.runningJob(false)

	errFrame := frameOf(t, wire.EventError, wire.Err{
		JobID: jobID, Code: wire.CodeRunFailed, Msg: "run produced no retained result",
		At: float64(f.clk.now.Unix()), // no IncidentID
	})
	if err := f.sl.routeFrame(errFrame); err != nil {
		t.Fatalf("routeFrame(job.error without incident): %v", err)
	}
	j, err := f.q.Get(jobID)
	if err != nil {
		t.Fatalf("Get after the terminal: %v", err)
	}
	if j.Status != queue.StatusError {
		t.Fatalf("row status = %s, want error", j.Status)
	}
	if want := wire.CodeRunFailed + ":run produced no retained result"; j.Error != want {
		t.Fatalf("row error = %q, want %q", j.Error, want)
	}
}

// TestWireErrIncidentIDIsOpaqueNotSniffed: the identity is never sniffed from
// the message and never a new code — a frame whose message CONTAINS an id-
// shaped string still terminalizes with the frame's own code and message, and
// a frame carrying an id in the message only (no IncidentID field) is the
// unknown-cause shape. The decode is the field's, never the text's.
func TestWireErrIncidentIDIsOpaqueNotSniffed(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	jobID, _ := f.runningJob(false)

	// The message names an id-shaped string; the field is empty. The terminal
	// is the frame's own — the message text is never read for an identity.
	errFrame := frameOf(t, wire.EventError, wire.Err{
		JobID: jobID, Code: wire.CodeRunFailed, Msg: "failed under stop-grant-xyz789",
		At: float64(f.clk.now.Unix()),
	})
	if err := f.sl.routeFrame(errFrame); err != nil {
		t.Fatalf("routeFrame(job.error with id-shaped message): %v", err)
	}
	j, err := f.q.Get(jobID)
	if err != nil {
		t.Fatalf("Get after the terminal: %v", err)
	}
	if want := wire.CodeRunFailed + ":failed under stop-grant-xyz789"; j.Error != want {
		t.Fatalf("row error = %q, want the frame's own message verbatim %q", j.Error, want)
	}
}

// TestWireErrIncidentIDValidateUnchanged: the additive field never tightens
// the wire contract — an Err with an incident id still validates exactly like
// one without (the field is additive and optional; Validate is unchanged).
func TestWireErrIncidentIDValidateUnchanged(t *testing.T) {
	t.Parallel()
	good := wire.Err{JobID: "j1", Code: wire.CodeRunFailed, Msg: "m", At: 1, IncidentID: "stop-grant-abc"}
	if err := good.Validate(); err != nil {
		t.Fatalf("a well-formed Err with an incident id must validate: %v", err)
	}
	empty := wire.Err{JobID: "j2", Code: wire.CodeRunFailed, Msg: "m", At: 1}
	if err := empty.Validate(); err != nil {
		t.Fatalf("the empty-id shape must validate exactly as before: %v", err)
	}
	// The field is omitempty on the wire: an empty id never rides the frame.
	body, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(body); got != `{"job_id":"j2","code":"run_failed","message":"m","at":1}` {
		t.Fatalf("empty-id frame payload = %s, want the pre-field shape exactly", got)
	}
}

// ---------------------------------------------------------------------------
// The behavioral pin (the discriminating proof the identity REACHES the
// queue's breaker, not merely the queue's terminal shape).
//
// The pass-through tests above prove the frame decodes and the terminal row is
// right; they do NOT prove the identity survived `s.fail(..., e.IncidentID)`
// into `q.Fail`. Dropping `e.IncidentID` at the gateway Err branch leaves every
// row-shape assertion green while the breaker silently counts per-attempt.
//
// The discriminating property is the review's own scenario (case 1,
// queue/entrybreaker_incident_test.go): ONE identified incident (one id) across
// enough jobs to reach the entry breaker's threshold is ONE count — absorbed by
// identity — so the entry is NOT demoted. The same terminals with the id
// DROPPED are unknown-cause: per-attempt counting DOES demote the entry. The
// gateway package cannot read the breaker's unexported state, so the pin
// observes through the public surface: a demoted entry is skipped by the walk,
// and a queued job whose only other entry is busy reads the named
// `entry_breaker_held` hold in `q.WaitHolds()`.
//
//   - threshold 3, THREE same-id terminals through the REAL routeFrame job.error
//     path → absorbed (streak stays 1) → GPU-A NOT demoted → the probe
//     dispatches on GPU-A. GREEN on the real code.
//   - the mutation (drop e.IncidentID) → unknown-cause per-attempt → streak
//     reaches 3 at the third terminal → GPU-A DEMOTED → the probe (GPU-B busy in
//     the fixture) is held `entry_breaker_held`. RED under the mutation.
// ---------------------------------------------------------------------------

// incidentSeam is the entry-aware dispatch seam the pin drives: it answers
// EntryFree per entry and records the entry each accepted offer ran on (the
// queue marks the accept's entry as the row's executed_entry — the key the
// breaker counts on). It mirrors queue's burstSeam but is local to this test so
// the shared gateway fixtures stay untouched.
type incidentSeam struct {
	free     map[string]bool
	accepted map[string]string // entry -> job id accepted there
}

func (s *incidentSeam) Offer(wire.Dispatched) queue.OfferOutcome { return queue.OfferRefused }
func (s *incidentSeam) Cancel(string) error                      { return nil }
func (s *incidentSeam) EntryFree(entry string) bool              { return s.free[entry] }

// OfferEntry accepts the job on entry when it is free, recording the entry as
// the job's executed_entry (the queue writes it from the accepted entry).
func (s *incidentSeam) OfferEntry(entry string, d wire.Dispatched) queue.OfferOutcome {
	if !s.free[entry] {
		return queue.OfferBusy
	}
	s.accepted[entry] = d.JobID
	return queue.OfferAccepted
}

// incidentFixture composes a two-entry queue for the breaker pin: persona
// "chat.t" with card_chain ["GPU-A", "GPU-B"], the entry breaker declared at
// threshold 3 / hold 300 s, and a stream listener over it (the production
// terminal path). The fixture's seam keeps GPU-B busy, so every accepted job
// lands on GPU-A — the one entry's runtime the incident counts on.
type incidentFixture struct {
	q   *queue.Queue
	sl  *StreamListener
	clk *fakeClockAt
}

func newIncidentFixture(t *testing.T) *incidentFixture {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json":   `{"models": {"chat.t": {"id": "chat.t", "path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M", "context": 4096, "kv_type": "Q8_K", "size_bytes": 1000}}}`,
		"cards.json":    `{"cards": [{"uuid": "GPU-A", "bdf": "00000000:01:00.0", "vram_floor_mb": 3000, "resident_lane": "chat.t", "resident_model_key": "chat.t"}, {"uuid": "GPU-B", "bdf": "00000000:02:00.0", "vram_floor_mb": 3000, "resident_lane": "chat.t", "resident_model_key": "chat.t"}], "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}, "entry_breaker_consecutive": 3, "entry_breaker_hold_seconds": 300}}`,
		"personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"], "model": "chat.t", "card_chain": ["GPU-A", "GPU-B"], "default_priority": 3}]}`,
	}
	for name, body := range files {
		if err := writeFile(filepath.Join(dir, name), body); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	clk := &fakeClockAt{now: time.Unix(1_730_000_000, 0)}
	q, err := queue.New(reg, queue.Options{Path: filepath.Join(dir, "queue.sqlite3"), Clock: clk})
	if err != nil {
		t.Fatalf("queue.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	sl, err := NewStreamListener(q, StreamOptions{GenStorePath: filepath.Join(dir, "generations.sqlite3"), Conn: unboundListener{}, Clock: clk})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	return &incidentFixture{q: q, sl: sl, clk: clk}
}

// admitRunning admits one sessionless chat.t job (the llm.chat persona needs no
// session identity) and dispatches it through the seam's walk, so its
// ExecutedEntry is GPU-A — the entry the breaker counts on.
func (f *incidentFixture) admitRunning(t *testing.T, seam *incidentSeam) string {
	t.Helper()
	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	_, out, err := f.q.Dispatch(seam)
	if err != nil || out != queue.OfferAccepted {
		t.Fatalf("Dispatch = (%v,%v), want accepted", out, err)
	}
	j, err := f.q.Get(adm.Job.JobID)
	if err != nil {
		t.Fatalf("Get after dispatch: %v", err)
	}
	if j.ExecutedEntry != "GPU-A" {
		t.Fatalf("ExecutedEntry = %q, want GPU-A (the entry the breaker counts on)", j.ExecutedEntry)
	}
	return adm.Job.JobID
}

// TestOneIdentifiedIncidentThroughTheListenerDoesNotDemoteTheEntry is the
// gateway's behavioral pin on the identity's DESTINATION: three run_failed
// terminals carrying the SAME incident id, routed through the listener's real
// job.error path (routeFrame → Err branch → s.fail → q.Fail), count ONCE in the
// entry breaker — absorbed by identity — so GPU-A is NOT demoted and a waiting
// probe dispatches on it. The mutation (the gateway Err branch dropping
// e.IncidentID) makes the same three terminals unknown-cause per-attempt
// failures: the streak reaches the threshold and GPU-A is demoted, the probe is
// held `entry_breaker_held` (its only other entry, GPU-B, is busy in the
// fixture). The pin is RED under that mutation and GREEN on the real code.
func TestOneIdentifiedIncidentThroughTheListenerDoesNotDemoteTheEntry(t *testing.T) {
	t.Parallel()
	f := newIncidentFixture(t)
	seam := &incidentSeam{
		free:     map[string]bool{"GPU-A": true, "GPU-B": false}, // GPU-B busy: every job lands on GPU-A
		accepted: map[string]string{},
	}

	const incident = "stop-grant-gateway-pin-001"

	// Three jobs accepted on GPU-A while the incident stands (the incident's
	// shape: three live generations when the arbiter stop hit). The fixture's
	// seam keeps GPU-B busy so all three land on the ONE counted entry.
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, f.admitRunning(t, seam))
	}

	// The stop's terminals land through the REAL listener path, each carrying
	// the SAME incident id. 2 s apart (the terminals are separated — a
	// timestamp-based dedup could not absorb them; only the identity does).
	for _, id := range ids {
		errFrame := frameOf(t, wire.EventError, wire.Err{
			JobID: id, Code: wire.CodeRunFailed, Msg: "backend is stopped or an arbiter stop is in progress",
			At: float64(f.clk.now.Unix()), IncidentID: incident,
		})
		if err := f.sl.routeFrame(errFrame); err != nil {
			t.Fatalf("routeFrame(job.error with incident): %v", err)
		}
		f.clk.advance(2 * time.Second)
	}

	// The three jobs terminalized with their own terminals (the collapse is in
	// the COUNT, never in the job outcome).
	for _, id := range ids {
		j, err := f.q.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if j.Status != queue.StatusError {
			t.Fatalf("job %s status = %s, want error", id, j.Status)
		}
	}

	// The discriminating observation: the entry is NOT demoted (the identity
	// absorbed the storm). A probe job admits and dispatches on GPU-A — the
	// walk's first chain entry, still serving. Under the mutation (the id
	// dropped at the gateway) GPU-A would be demoted and this dispatch would be
	// refused with `entry_breaker_held` instead.
	probe := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if probe.Error != nil {
		t.Fatalf("Admit probe: %v", probe.Error)
	}
	seam.free["GPU-A"] = true
	d, out, err := f.q.Dispatch(seam)
	if err != nil {
		t.Fatalf("probe Dispatch: %v", err)
	}
	if out != queue.OfferAccepted {
		w := f.q.WaitHolds()[probe.Job.JobID]
		if w.Reason == string(queue.EntryBreakerHeld) {
			t.Fatalf("GPU-A was demoted (the identity did NOT absorb the incident): probe held %q — "+
				"the gateway dropped e.IncidentID and the breaker counted per-attempt", w.Reason)
		}
		t.Fatalf("probe dispatch = %v (want accepted; GPU-A must not be demoted), hold=%+v", out, w)
	}
	if d.JobID != probe.Job.JobID {
		t.Fatalf("probe dispatched %s, want %s", d.JobID, probe.Job.JobID)
	}
	if d.Persona != "chat.t" {
		t.Fatalf("probe dispatched persona %q, want chat.t", d.Persona)
	}
}
