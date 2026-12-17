package gateway

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Clear-path contracts (INV-queue-9's boot disposition; the client-gone clear
// path — the original's request_job_cancel):
//
//   - BootRecover terminalizes an interrupted running identity ONLY on
//     positive proof (execution released it, or its serving execution process
//     is gone) with a NAMED reason, keeps a possibly-live one running, retains
//     every row, and clears nothing on unknown evidence.
//   - requestJobCancel clears through the state machine's own verbs
//     (prepared -> marked abandon; queued -> cancelled in place; running ->
//     cancellation REQUESTED, never terminalized here) and deletes nothing.

// clearFixture is the minimal production-shaped composition: a validated
// registry, the durable queue, the arbiter and a stream listener over an
// unbound socket seam (nothing serves; the test drives the pieces directly).
type clearFixture struct {
	t   *testing.T
	reg *config.Registry
	q   *queue.Queue
	sl  *StreamListener
	s   *Server
	clk *fakeClockAt
	dir string
}

// fakeClockAt is a manually advanced queue clock.
type fakeClockAt struct{ now time.Time }

func (c *fakeClockAt) Now() time.Time                  { return c.now }
func (c *fakeClockAt) Since(t time.Time) time.Duration { return c.now.Sub(t) }
func (c *fakeClockAt) advance(d time.Duration)         { c.now = c.now.Add(d) }

// acceptSeam is the CardAdmit seam that accepts every offer (dispatching a job
// to running).
type acceptSeam struct{}

func (acceptSeam) Offer(d wire.Dispatched) queue.OfferOutcome { return queue.OfferAccepted }
func (acceptSeam) Cancel(jobID string) error                  { return nil }

// unboundListener is a listener that owns no OS socket (wiring's dry-run seam).
type unboundListener struct{}

func (unboundListener) Accept() (net.Conn, error) { return nil, errors.New("unbound") }
func (unboundListener) Close() error              { return nil }
func (unboundListener) Addr() net.Addr            { return unboundAddr("test") }

type unboundAddr string

func (a unboundAddr) Network() string { return "test" }
func (a unboundAddr) String() string  { return string(a) }

// stubVRAM satisfies the arbiter's probe seam (nothing loads in these tests).
type stubVRAM struct{}

func (stubVRAM) FreeMB(string, time.Time) (int, error) { return 4096, nil }

func newClearFixture(t *testing.T) *clearFixture {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models": {"chat.t": {"id": "chat.t",
			"path": "/var/lib/mg3/models/chat.t.gguf", "quantization": "Q6_K_M",
			"context": 4096, "kv_type": "Q8_K", "size_bytes": 1000},
			"model-o.device-a": {"path": "/data/device-a/models/Model-O-1.0-9B-MTP-Q6_K.gguf",
			"quantization": "Q6_K", "context": 65536, "kv_type": "Q8_K"},
			"model-o-chat": {"path": "/data/device-a/models/Model-O-1.0-9B-MTP-Q6_K.gguf",
			"quantization": "Q6_K", "context": 65536, "kv_type": "Q8_K"},
			"model-coder": {"path": "/data/device-a/models/model-coder.gguf",
			"quantization": "Q5_K_M", "context": 65536, "kv_type": "Q8_K"},
			"model-coder-alt": {"path": "/data/device-a/models/model-medium.gguf",
			"quantization": "IQ2", "context": 65536, "kv_type": "Q8_K"},
			"model-o-ablit": {"path": "/data/device-a/models/model-alt.gguf",
			"quantization": "Q6_K", "context": 65536, "kv_type": "Q8_K"}}}`,
		"cards.json": `{"cards": [{"uuid": "GPU-test", "bdf": "00000000:01:00.0",
			"vram_floor_mb": 3000, "resident_lane": "chat.t", "resident_model_key": "chat.t"}],
			"slots": {"remote-device-a": {"host": "127.0.0.1", "port": 8081,
			"endpoint": "http://127.0.0.1:8081/v1/chat/completions", "enabled": true,
			"model": "model-o.device-a",
			"advertised": "/data/device-a/models/Model-O-1.0-9B-MTP-Q6_K.gguf",
			"wake": "http://127.0.0.1:9090/v1/runtime/device-a/wake"}},
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`, "personas.json": `{"personas": [{"persona": "chat.t", "capabilities": ["llm.chat"],
			"model": "chat.t", "card_chain": ["GPU-test"], "default_priority": 3}]}`,
		// The launcher registry's name set (INV-config-5's wake vocabulary —
		// config/launchers.json keys, read by core/config/launchers.go).
		// Names only: the argv knobs belong to host supervision's own reader
		// and are not exercised here.
		"launchers.json": `{"model-o-chat": {}, "model-coder": {}, "model-coder-alt": {}, "model-o-ablit": {}}`,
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
	arb, err := arbiter.New(reg, reg.Cards(), filepath.Join(dir, "arbiter.sqlite3"), stubVRAM{})
	if err != nil {
		t.Fatalf("arbiter.New: %v", err)
	}
	sl, err := NewStreamListener(q, StreamOptions{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Conn:         unboundListener{},
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("NewStreamListener: %v", err)
	}
	t.Cleanup(sl.Stop)
	s, err := New(reg, q, arb, Options{
		GenStorePath: filepath.Join(dir, "generations.sqlite3"),
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &clearFixture{t: t, reg: reg, q: q, sl: sl, s: s, clk: clk, dir: dir}
}

// runningJob admits and dispatches one job to running and binds a generation
// row for it. released sets the generation's release proof.
func (f *clearFixture) runningJob(released bool) (jobID, genID string) {
	f.t.Helper()
	adm := f.q.Admit(queue.AdmitInput{
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		f.t.Fatalf("Admit: %v", adm.Error)
	}
	if _, out, err := f.q.Dispatch(acceptSeam{}); err != nil || out != queue.OfferAccepted {
		f.t.Fatalf("Dispatch = (%v,%v), want accepted", out, err)
	}
	genID = adm.Job.JobID
	now := float64(f.clk.now.Unix())
	if err := f.sl.gen.upsert(Generation{
		GenID: genID, QueueJobID: adm.Job.JobID, Persona: "chat.t",
		State: "admitted", Owner: genID,
		Released: released, CreatedTS: now, UpdatedTS: now,
	}, now); err != nil {
		f.t.Fatalf("gen upsert: %v", err)
	}
	return adm.Job.JobID, genID
}

func writeFile(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o644)
}

// TestBootRecoverDispositionsInterruptedRunningIdentities pins the boot
// disposition (INV-queue-9's consumption path): positive release -> named
// lost-result terminal; pre-epoch start -> named restart terminal; a job under
// the live execution epoch -> RE-ADOPTED (still running). Rows are retained
// and their generations marked terminal with them.
func TestBootRecoverDispositionsInterruptedRunningIdentities(t *testing.T) {
	f := newClearFixture(t)

	lostResult, genReleased := f.runningJob(true)
	lostRestart, _ := f.runningJob(false)
	f.clk.advance(2 * time.Hour)
	live, genLive := f.runningJob(false)

	epoch := f.clk.now.Add(-1 * time.Hour) // started T0 rows predate it; the live row does not
	rep, err := f.sl.BootRecover(BootRecoveryEvidence{ExecEpochStart: epoch, ExecEpochKnown: true})
	if err != nil {
		t.Fatalf("BootRecover: %v", err)
	}
	if got := rep.LostCodes(); got[lostResult] != bootLostResultCode || got[lostRestart] != bootRestartCode {
		t.Fatalf("lost codes = %v, want %s->%s and %s->%s", got, lostResult, bootLostResultCode, lostRestart, bootRestartCode)
	}
	if len(rep.Readopted) != 1 || rep.Readopted[0] != live {
		t.Fatalf("readopted = %v, want [%s] (a job under the live execution epoch is never cleared)", rep.Readopted, live)
	}

	// Named terminals, rows retained (never deleted).
	for id, want := range map[string]string{
		lostResult:  bootLostResultCode + ":" + bootLostResultMsg,
		lostRestart: bootRestartCode + ":" + bootRestartMsg,
	} {
		j, err := f.q.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if j.Status != queue.StatusError || j.Error != want {
			t.Errorf("row %s = (%v,%q), want error %q", id, j.Status, j.Error, want)
		}
	}
	// The re-adopted row is untouched: still running, no terminal.
	if j, err := f.q.Get(live); err != nil || j.Status != queue.StatusRunning {
		t.Fatalf("readopted row = (%v,%v), want running", j, err)
	}
	// The interrupted generations are terminal with their rows (no phantom
	// replay, resume answers generation_terminal).
	if g, ok := f.sl.GenerationState(genReleased); !ok || !g.Terminal {
		t.Errorf("lost generation terminal = (%+v,%v), want terminal", g, ok)
	}
	if g, ok := f.sl.GenerationState(genLive); !ok || g.Terminal {
		t.Errorf("live generation = (%+v,%v), want non-terminal", g, ok)
	}
}

// TestBootRecoverKeepsRowsOnUnknownEpoch is the fail-safe half: an unmeasured
// execution epoch never clears anything a positive release does not close.
func TestBootRecoverKeepsRowsOnUnknownEpoch(t *testing.T) {
	f := newClearFixture(t)
	jobID, _ := f.runningJob(false)

	rep, err := f.sl.BootRecover(BootRecoveryEvidence{ExecEpochKnown: false})
	if err != nil {
		t.Fatalf("BootRecover: %v", err)
	}
	if len(rep.LostResult)+len(rep.LostRestart) != 0 || len(rep.Readopted) != 1 {
		t.Fatalf("report = %+v, want everything re-adopted on unknown epoch", rep)
	}
	if j, err := f.q.Get(jobID); err != nil || j.Status != queue.StatusRunning {
		t.Fatalf("row = (%v,%v), want running (unknown evidence never clears)", j, err)
	}
}

// TestBootRecoverExpiresStalePreparedRows: the strict recovery's INV-queue-2
// half runs with the disposition — a prepared row past the lease window
// CAS-expires to `prepared_expired` and is retained.
func TestBootRecoverExpiresStalePreparedRows(t *testing.T) {
	f := newClearFixture(t)
	adm := f.q.Admit(queue.AdmitInput{
		UID:     "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	f.clk.advance(time.Hour) // past the 30-minute prepared window

	rep, err := f.sl.BootRecover(BootRecoveryEvidence{ExecEpochKnown: false})
	if err != nil {
		t.Fatalf("BootRecover: %v", err)
	}
	if rep.PreparedExpired != 1 {
		t.Fatalf("prepared_expired = %d, want 1", rep.PreparedExpired)
	}
	j, err := f.q.Get(adm.Job.JobID)
	if err != nil || j.Status != queue.StatusError || j.Error != "prepared_expired" {
		t.Fatalf("expired row = (%v,%q,%v), want error prepared_expired (row retained)", j.Status, j.Error, err)
	}
}

// TestRequestJobCancelClearsByState pins the client-gone clear path (the
// the original's request_job_cancel): prepared is abandoned into its marked
// terminal, queued is cancelled in place, running is REQUESTED (never
// terminalized here — the positive release is the execution plane's cancelled
// result), and a terminal row is untouched. Nothing is deleted.
// An ESC cancels that job only. Live 2026-11-09: a session-wide purge killed
// the operator's next message, sent in the same second as the ESC, and left
// its generation open, so opencode spun forever.
func TestRequestJobCancelSparesTheSessionsOtherJobs(t *testing.T) {
	f := newClearFixture(t)
	f.s.cancelSink = func(string, string) error { return nil }
	admit := func() string {
		r := f.q.Admit(queue.AdmitInput{Persona: "chat.t", SessionID: "ses-1",
			Payload: json.RawMessage(`{"messages":[]}`)})
		if r.Error != nil {
			t.Fatalf("Admit: %v", r.Error)
		}
		return r.Job.JobID
	}
	escd, next := admit(), admit()

	f.s.requestJobCancel(escd, cancelReasonClientGone)

	if j, err := f.q.Get(escd); err != nil || j.Status != queue.StatusCancelled {
		t.Errorf("ESC'd row = (%v,%v), want cancelled", j.Status, err)
	}
	if j, err := f.q.Get(next); err != nil || j.Status != queue.StatusQueued {
		t.Errorf("the session's next message = (%v,%v), want still queued", j.Status, err)
	}
}

func TestRequestJobCancelClearsByState(t *testing.T) {
	f := newClearFixture(t)
	var sent []string
	f.s.cancelSink = func(jobID, reason string) error {
		sent = append(sent, jobID+"|"+reason)
		return nil
	}

	// running: cancellation requested only. Dispatched first so it is the
	// only queued row when the fixture offers.
	running, _ := f.runningJob(false)
	// prepared: marked abandon, never deleted.
	prep := f.q.Admit(queue.AdmitInput{
		UID:     "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if prep.Error != nil {
		t.Fatalf("Admit prepared: %v", prep.Error)
	}
	// queued: cancelled in place.
	qadm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if qadm.Error != nil {
		t.Fatalf("Admit queued: %v", qadm.Error)
	}

	f.s.requestJobCancel(prep.Job.JobID, cancelReasonClientGone)
	f.s.requestJobCancel(qadm.Job.JobID, cancelReasonClientGone)
	f.s.requestJobCancel(running, cancelReasonClientGone)

	j, err := f.q.Get(prep.Job.JobID)
	if err != nil || j.Status != queue.StatusError ||
		j.Error != queue.PreparedAbandonMark+cancelReasonClientGone {
		t.Errorf("prepared row = (%v,%q,%v), want marked abandon %q", j.Status, j.Error, err,
			queue.PreparedAbandonMark+cancelReasonClientGone)
	}
	if j, err := f.q.Get(qadm.Job.JobID); err != nil || j.Status != queue.StatusCancelled {
		t.Errorf("queued row = (%v,%v), want cancelled", j, err)
	}
	if j, err := f.q.Get(running); err != nil || j.Status != queue.StatusRunning {
		t.Errorf("running row = (%v,%v), want running until the positive release lands", j, err)
	}
	// The wire cancellation rides with the original's typed reason for both
	// live rows (queued: drop the in-flight offer; running: the abort).
	want := map[string]bool{
		qadm.Job.JobID + "|" + cancelReasonClientGone: true,
		running + "|" + cancelReasonClientGone:        true,
	}
	if len(sent) != 2 || !want[sent[0]] || !want[sent[1]] {
		t.Errorf("cancel requests = %v, want one per live row with reason %q", sent, cancelReasonClientGone)
	}

	// A terminal row is untouched and nothing is re-sent.
	before := len(sent)
	f.s.requestJobCancel(qadm.Job.JobID, cancelReasonClientGone)
	if len(sent) != before {
		t.Errorf("terminal row re-sent a cancel request: %v", sent)
	}

	// No seam wired: a running row is kept (never a fake release), no panic.
	f.s.cancelSink = nil
	f.s.requestJobCancel(running, cancelReasonClientGone)
	if j, err := f.q.Get(running); err != nil || j.Status != queue.StatusRunning {
		t.Errorf("running row without a seam = (%v,%v), want running (fail-safe)", j, err)
	}
}

// --- 2026-10-29 factory fix (the result-eating factory) --------------------

// frameOf marshals one kindless event payload (the frame payload shape the
// listener re-attaches the envelope kind to).
func frameOf(t *testing.T, kind string, ev wire.Event) wire.Frame {
	t.Helper()
	body, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal %s: %v", kind, err)
	}
	return wire.Frame{Seq: 1, Kind: kind, Payload: body}
}

// TestRejectedTerminalFrameDispositionsNamedError pins the rejected-terminal
// disposition (decision invariant 3): an identifiably job-terminal frame that
// fails wire validation terminalizes the job with the NAMED error
// `result_invalid:<detail>` and is consumed (the reader acks it — the stream
// continues, no flap, no zombie). Never done, never stays running.
func TestRejectedTerminalFrameDispositionsNamedError(t *testing.T) {
	f := newClearFixture(t)
	jobID, genID := f.runningJob(false)

	// tool_followup without executed_runtime: the boundary's own rejection.
	rejected := frameOf(t, wire.EventResult, wire.Result{
		JobID: jobID, Payload: json.RawMessage(`{"choices":[]}`),
		ToolFollowup: true, At: 1,
	})
	if err := f.sl.routeFrame(rejected); err != nil {
		t.Fatalf("an identifiable rejected terminal must be dispositioned, not fail the stream: %v", err)
	}
	j, err := f.q.Get(jobID)
	if err != nil || j.Status != queue.StatusError ||
		j.Error != wire.CodeResultInvalid+":tool_followup requires executed_runtime" {
		t.Fatalf("row = (%v,%q,%v), want error %q", j.Status, j.Error, err,
			wire.CodeResultInvalid+":tool_followup requires executed_runtime")
	}
	if g, ok := f.sl.GenerationState(genID); !ok || !g.Terminal {
		t.Errorf("generation = (%+v,%v), want terminal with the named error", g, ok)
	}
	if n := f.sl.DispositionedFrames()[wire.EventResult]; n != 1 {
		t.Errorf("DispositionedFrames[job.result] = %d, want 1 (counted, never silent)", n)
	}

	// A job.error frame that fails validation names the same terminal.
	job2, _ := f.runningJob(false)
	rejectedErr := frameOf(t, wire.EventError, wire.Err{JobID: job2, At: 1}) // no code
	if err := f.sl.routeFrame(rejectedErr); err != nil {
		t.Fatalf("identifiable rejected job.error must be dispositioned: %v", err)
	}
	if j, err := f.q.Get(job2); err != nil || j.Status != queue.StatusError ||
		!strings.HasPrefix(j.Error, wire.CodeResultInvalid+":") {
		t.Fatalf("row = (%v,%q,%v), want error %q:...", j.Status, j.Error, err, wire.CodeResultInvalid)
	}

	// Unidentifiable garbage (no job_id) keeps the fail-loudly contract.
	garbage := wire.Frame{Seq: 1, Kind: wire.EventResult,
		Payload: json.RawMessage(`{"payload":"orphan","at":1.0}`)}
	if err := f.sl.routeFrame(garbage); err == nil {
		t.Fatal("unidentifiable garbage must fail loudly (protocol error)")
	}
}

// TestUnusableResultBodyNeverLandsDone pins invariant 2's consumer half: a
// done receipt whose body is not a usable completion (valid JSON, no choices)
// terminalizes the named error — never a fake success, never silent. A good
// body completes done with its sanitized telemetry recorded.
func TestUnusableResultBodyNeverLandsDone(t *testing.T) {
	f := newClearFixture(t)
	badBody, _ := f.runningJob(false)
	if err := f.sl.routeFrame(frameOf(t, wire.EventResult, wire.Result{
		JobID: badBody, Payload: json.RawMessage(`{"foo":1}`), At: 1,
	})); err != nil {
		t.Fatalf("routeFrame: %v", err)
	}
	j, err := f.q.Get(badBody)
	if err != nil || j.Status != queue.StatusError ||
		j.Error != wire.CodeResultInvalid+":the stored result carries no completion choice" {
		t.Fatalf("row = (%v,%q,%v), want the named error", j.Status, j.Error, err)
	}

	// The 2026-11-14 excluded_runtime-deepseek body (empty content, empty
	// finish_reason, no usage): the projection never fabricates `stop` for a
	// turn the backend never ended.
	unfinished, _ := f.runningJob(false)
	if err := f.sl.routeFrame(frameOf(t, wire.EventResult, wire.Result{
		JobID: unfinished, At: 1,
		Payload: json.RawMessage(`{"choices":[{"finish_reason":"","index":0,"message":{"content":"","role":"assistant"}}],"id":"chatcmpl-77d7c56d01174241a52bd14f","object":"chat.completion"}`),
	})); err != nil {
		t.Fatalf("routeFrame(unfinished): %v", err)
	}
	if j, err := f.q.Get(unfinished); err != nil || j.Status != queue.StatusError ||
		j.Error != wire.CodeResultInvalid+":the stored result carries no finish reason" {
		t.Fatalf("unfinished row = (%v,%q,%v), want the named error", j.Status, j.Error, err)
	}

	// POS contrast: the identical envelope with a good body and sanitized
	// telemetry lands done and records the generation record (invariant 1's
	// consumer half: the completion body survives its telemetry).
	good, _ := f.runningJob(false)
	rec := wire.Timings{PromptTokens: 10, CachedTokens: 5, GeneratedTokens: 7,
		TTFTMs: 50, KVClassAtStart: wire.KVClassWarm, Model: "m", Card: "c"}
	rec.Sanitize()
	if err := f.sl.routeFrame(frameOf(t, wire.EventResult, wire.Result{
		JobID: good, Payload: json.RawMessage(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
		At: 1, Timings: &rec,
	})); err != nil {
		t.Fatalf("routeFrame(good): %v", err)
	}
	if j, err := f.q.Get(good); err != nil || j.Status != queue.StatusDone || j.Error != "" {
		t.Fatalf("good row = (%v,%q,%v), want done", j.Status, j.Error, err)
	}
	if tel, ok, err := f.q.TelemetryForJob(good); err != nil || !ok || tel.Timings == nil ||
		tel.Timings.CachedTokens != 5 || tel.Timings.TTFTMs != 50 {
		t.Fatalf("telemetry = (%+v,%v,%v), want the sanitized record recorded", tel, ok, err)
	}
}
