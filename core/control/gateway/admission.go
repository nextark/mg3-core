package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// upstreamInvalidUID is the sanitized precise rejection code for a malformed
// idempotency uid (INV-gateway-7's envelope: the stable public code stays
// bad_request; this rides upstream_code).
const upstreamInvalidUID = "invalid_idempotency_uid"

// Admission (INV-gateway-2, INV-gateway-3; the wire contract per the operator
// ruling 2026-10-28).
//
// A chat request admits a job to the durable queue. There is no authentication:
// any loopback caller may call this route. The wire contract:
//
//   - `model` (required) names a PERSONA; the optional body `persona` overrides
//     it as the selector. The selector must resolve to a registered persona —
//     unknown or absent is 400 with the valid persona names in the message.
//   - optional `priority` (legacy `queue_priority`) 0-5 is honored as-is; the
//     0-5 range is the queue's admission rule (the stable INV-gateway-7
//     rejection). Declared 0 is the operator's P0 root lane (INV-queue-3 as
//     amended 2026-12-14): admitted only from a root-lane persona
//     (queue.root_lane_personas) — the queue answers the named refusal for any
//     other persona — and never a persona default. No declaration -> the
//     selected persona's `priority.default` rules (INV-queue-3 amended:
//     declared 0-5 exactly, else persona default, nothing else).
//   - optional `idempotency_uid` (64 hex when present): a retry with the same
//     uid adopts the existing job/receipt instead of minting a new one —
//     keyed on the uid ALONE (INV-queue-1). A uid'd request starts prepared
//     and must be released exactly once (INV-queue-2).
//   - optional `named_model`: opaque pass-through to the job's NamedModel
//     (INV-queue-14). No registry-membership gate: it is compared, never
//     interpreted, and a job that names one waits for exactly that profile.
//   - everything else in the request is ignored.
//
// Two paths:
//
//   - the idempotent path (uid present): uid validation, and a repeat
//     admission adopts the existing durable job/receipt (INV-queue-3: the
//     durable receipt in any state, terminal-exactly-once);
//   - the non-idempotent path (no uid): the queue mints a fresh queued job and
//     accepts only the `queued` state (INV-gateway-3).

// admitResult carries the gateway's admission decision back to the HTTP layer.
type admitResult struct {
	// genID is the contract-scoped generation id (client-facing job id). It
	// IS the queue's durable job id: one job, one id.
	genID string
	// adopted reports this was a retry of an existing identity (INV-gateway-3).
	adopted bool
	// status is the durable state at admit time (for the receipt).
	status queue.Status
	// priority is the job's admitted priority (the receipt echoes it — the
	// reference receipt field the callers pin).
	priority int
}

// handleChat serves POST /v1/chat/completions: the blocking OpenAI-shaped
// surface (the mg3 ground truth, gateway/__main__.py). The request runs
// as a normal queued job — queue-first, like every admit — and the completed
// turn is answered in the OpenAI shape:
//
//   - stream=true (agentic CLIs hard-code it — mg3's "coder de-stream"):
//     the completed result is replayed as the synthetic two-chunk SSE — a head
//     chunk carrying the answer delta and a tail chunk carrying finish_reason
//     and usage, then [DONE] (writeSSE);
//   - otherwise: a full chat.completion body.
//
// It waits for the generation to go terminal (bounded chatCompletionWait,
// polling chatCompletionPoll); on timeout or client disconnect it falls back
// to the async receipt (writeReceipt) so callers can still poll — never a hang.
// A terminal generation that reached its end WITHOUT a retained answer (a
// failed or cancelled run) is the named failure below, never a fabricated
// completion.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	cr, ok := decodeChatRequest(w, r)
	if !ok {
		return
	}
	res, ok := s.admit(r, cr, w)
	if !ok {
		return
	}
	// THE WIRE HEARTBEAT (the original's queue_stream.py:180-184, see
	// keepAliveEvery): a STREAM caller's wait heartbeats every 15s so its
	// connection is never silent for minutes — silence is what killed the
	// session turns (the caller's own HTTP layer hung up at ~4 min, the
	// resulting cancel+purge made the session spin). The stream commits its
	// headers LAZILY at the first heartbeat: a wait that ends before it keeps
	// the ordinary JSON shapes (the ESC law's 202 receipt among them), and a
	// long wait becomes a live committed stream whose later fallbacks end
	// in-band (sseStreamError — a raw 202-JSON mid-stream is the "stream
	// ended without finish_reason" provider breakage).
	var beat func() error
	var onChunk func(string) error
	deltaFrames := 0
	streamOpen := false
	if cr.Stream {
		beat = func() error {
			// Every stream write is armed with a short write deadline first:
			// a vanished client's full socket buffer must fail the write, not
			// block a handler forever (a blocked write inside awaitTerminal's
			// select case starves even the wait deadline — the CLOSE-WAIT fd
			// leak of 2026-11-02). Best-effort: a writer without deadline
			// support still gets the error-propagation half of the fix.
			armStreamWrite(w)
			if !streamOpen {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.WriteHeader(http.StatusOK)
				streamOpen = true
				// The the original's opening frame (queue_stream.py:68): the stream
				// commits with content the instant it opens.
				if err := writeSSERole(w, res.genID); err != nil {
					return err
				}
			}
			// The the original's keep-alive (queue_stream.py:183 self._chunk({})): a
			// REAL completion chunk per tick — never a comment.
			if err := writeSSEKeepalive(w, res.genID); err != nil {
				return err
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return nil
		}
		// Live token deltas (the retired queue_stream): the stream commits at
		// the first chunk exactly like the first heartbeat, and each delta is
		// framed as an OpenAI chat.completion.chunk while the run proceeds.
		//
		// RE-ATTACH RULE (INV-gateway-8 restart case): a caller that adopts a
		// generation ALREADY RUNNING (its retry after a gateway restart or a
		// dropped socket) missed the deltas published before it arrived, and
		// the published prefix is not durable (deltas are display, the
		// retained completion is the record). Such a wait takes no live
		// deltas: it heartbeats and is answered the WHOLE synthesized
		// completion at the end — never a tail that starts mid-answer.
	}
	if cr.Stream && !(res.adopted && res.status == queue.StatusRunning) {
		onChunk = func(delta string) error {
			armStreamWrite(w)
			if !streamOpen {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.WriteHeader(http.StatusOK)
				streamOpen = true
			}
			if err := writeSSEDelta(w, res.genID, delta); err != nil {
				return err
			}
			deltaFrames++
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return nil
		}
	}
	// The resume bound is a safety rail (the original re-mints the successor
	// once per interrupted wait; each successor ADOPTS on repeat, so honest
	// retries converge and the bound only stops a pathological loop).
	const maxInterruptedResumes = 2
	resumes := 0
	var g Generation
	var outcome waitOutcome
	for {
		g, outcome = s.awaitTerminal(r, res.genID, beat, onChunk)
		if outcome == waitTerminal && ResumableGeneration(g.State, g.Released, g.PublishedPrefix, g.SuccessorID) && resumes < maxInterruptedResumes {
			// RESUME (the original's queue_stream.py:128-145): the work was
			// lost to a stream disconnect and NOTHING was published —
			// re-admit under the deterministic successor identity and keep
			// delivering. A partial prefix is NEVER appended to ("a native
			// continuation owns partial-output recovery") — that shape falls
			// through to the named terminal failure below.
			log.Printf("gateway: resuming interrupted generation=%s under successor uid (resume %d)", res.genID, resumes+1)
			cr.UID = g.SuccessorID
			next, ok := s.admit(r, cr, w)
			if !ok {
				return
			}
			res = next
			resumes++
			continue
		}
		break
	}
	if outcome != waitTerminal {
		if outcome == waitDraining {
			// The gateway is restarting under this wait (Server.Drain): the
			// run is NOT cancelled and the generation is NOT marked
			// interrupted — nothing was lost. The caller's retry of the same
			// identity adopts the running generation and is answered its
			// whole completion (the re-attach rule at onChunk).
			if streamOpen {
				sseStreamError(w, restartingCode, restartingMsg)
			} else {
				writeError(w, http.StatusServiceUnavailable, restartingCode, restartingCode, restartingMsg)
			}
			return
		}
		if outcome == waitClientGone {
			// The caller's connection closed mid-wait (ESC / crash / broken
			// pipe). Operator law 2026-10-30 (supersedes the 2026-10-29 "run
			// stands" reading): an ESC must NOT leave the job queued or being
			// inferred — the run is cancelled here. What stops at the backend
			// is the GENERATION only (the typed cooperative cancel below; the
			// model stays loaded and the session keeps its turn-end grace —
			// "pressing esc still needs to keep a grace just like a finished
			// tool call would", "15s or so maybe 30 to allow for subsequent
			// message without losing the model"). The old system cancelled the
			// same way: queue_stream.py:202 `reason="stream_client_disconnected"`.
			// requestJobCancel covers every non-terminal state (prepared clear,
			// queued cancel-in-place + generation release, running cancel at
			// the actor) and purges the session's queued children (G7).
			log.Printf("gateway: caller gone mid-wait; cancelling job=%s reason=%s", res.genID, cancelReasonClientGone)
			s.requestJobCancel(res.genID, cancelReasonClientGone)
			// THE INTERRUPTED MARK (INV-gateway-8; the original's
			// coder_stream_interrupted, idempotent_async.py:346-351): a
			// disconnect-cancelled generation is RESUMABLE work — record the
			// interruption and its deterministic successor uid durably so the
			// caller's transport retry can adopt and resume (the successor
			// uid is itself adopted on repeat — INV-queue-1 — so a retry
			// never mints a second generation of work). A deliberate cancel
			// (any other reason) never marks and never resumes.
			if cr.UID != "" {
				_ = s.gen.markInterrupted(res.genID, SuccessorUID(cr.UID), float64(s.clock.Now().Unix()))
			}
		}
		// Timeout falls back to the async receipt so callers can still poll —
		// never a hang. On timeout the run itself stands (the job keeps
		// running and stays pollable). An open stream ends in-band (the raw
		// 202-JSON mid-stream is exactly the "stream ended without
		// finish_reason" provider breakage) and names its poll route.
		if streamOpen {
			sseStreamError(w, "chat_completion_wait_expired",
				"the run is still queued and stays pollable; poll /v1/jobs/"+res.genID)
			return
		}
		s.writeReceipt(w, res)
		return
	}
	if g.Result == "" {
		// Terminal without a retained answer (failed or cancelled run): the
		// named failure, never an empty success.
		msg := "the run reached terminal without a retained answer"
		if j, err := s.queue.Get(g.QueueJobID); err == nil && j.Error != "" {
			msg = j.Error
		}
		if streamOpen {
			sseStreamError(w, "generation_failed", msg)
			return
		}
		writeError(w, http.StatusBadGateway, "generation_failed", "generation_failed", msg)
		return
	}
	comp, err := completedTurn(res.genID, g.Result, estimatePrompt(cr.Messages))
	if err != nil {
		if streamOpen {
			sseStreamError(w, "generation_failed", err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "generation_failed", "generation_failed", err.Error())
		return
	}
	if cr.Stream && deltaFrames > 0 {
		// The content already streamed live: close with the terminal chunk
		// only — never the content twice.
		if f, ok := w.(http.Flusher); ok {
			writeSSEFinish(w, res.genID, comp, f)
		} else {
			writeSSEFinish(w, res.genID, comp, nil)
		}
		return
	}
	if cr.Stream {
		chunks, err := completionSSEChunks(comp)
		if err != nil {
			if streamOpen {
				sseStreamError(w, "generation_failed", err.Error())
			} else {
				writeError(w, http.StatusBadGateway, "generation_failed", "generation_failed", err.Error())
			}
			return
		}
		if streamOpen {
			writeSSEChunks(w, chunks) // the stream headers are already committed
		} else {
			writeSSE(w, chunks)
		}
		return
	}
	writeJSON(w, http.StatusOK, comp)
}

// handleChatAsync serves POST /v1/chat/completions/async: the async receipt
// surface (mg3's /v1/chat/completions/async — what the persona-m/persona_n/persona-mu
// callers use). A new admit answers the 202 async receipt; a retry of one
// stable identity answers the durable receipt in any state (INV-gateway-3);
// a streaming request that finds a completed generation gets that replay as
// its answer (streamReplayIfReady), every other request the receipt. One
// body, and nothing here blocks: until 2026-12-01 a streaming request whose
// generation was not done got the receipt and then a poll of up to 300 s
// that ignored the caller's disconnect and the drain, with the SSE appended
// to the JSON body already sent.
func (s *Server) handleChatAsync(w http.ResponseWriter, r *http.Request) {
	cr, ok := decodeChatRequest(w, r)
	if !ok {
		return
	}
	res, ok := s.admit(r, cr, w)
	if !ok {
		return
	}
	if cr.Stream && s.streamReplayIfReady(w, res) {
		return
	}
	s.writeReceipt(w, res)
}

// waitOutcome is why awaitTerminal stopped (the two non-terminal causes have
// different clear semantics: a gone caller is the original's cancel trigger; a
// timed-out wait keeps the run and only falls back to the receipt).
type waitOutcome int

const (
	// waitTerminal: the generation reached its terminal state.
	waitTerminal waitOutcome = iota
	// waitClientGone: the caller disconnected mid-wait (ESC / broken pipe).
	waitClientGone
	// waitTimedOut: the bounded wait lapsed with the run still live.
	waitTimedOut
	// waitDraining: the gateway is shutting down (Server.Drain); the run
	// stands and the caller is told to retry the same request.
	waitDraining
)

// restartingCode is the in-band terminal a draining gateway answers every
// blocking wait with: retryable by contract (the run keeps executing and a
// retry of the same identity re-attaches), never a cancellation.
const restartingCode = "gateway_restarting"
const restartingMsg = "the gateway is restarting; the run continues — retry the same request to re-attach to it"

// cancelReasonClientGone is the original's cancellation reason for a stream
// client that went away (queue_stream.py close() -> reason=
// "stream_client_disconnected"): the typed evidence name, not prose.
const cancelReasonClientGone = "stream_client_disconnected"

// keepAliveEvery is the waiting stream's wire heartbeat — the original's exact
// mechanism and cadence (mg3 gateway queue_stream.py QueueStream: "if not
// self.lines and self.clock() - self.last_wire >= 15: self._chunk({})"): while
// the queue works, the stream emits a frame every 15 seconds so the caller's
// connection is never silent. A caller left silent for minutes is hung up by
// its own HTTP layer — live 2026-10-31: the provider's request aborted after
// ~4 MINUTES of total silence ("caller gone mid-wait"), the job was cancelled
// and the session's queued children purged, and the session resubmitted into
// the same wall (the spin). The heartbeat is an SSE COMMENT (": keepalive"):
// strictly ignorable by every OpenAI stream parser and never a fabricated
// delta.
const keepAliveEvery = 15 * time.Second

// awaitTerminal waits for the generation to reach its terminal state and
// reports why it stopped. The wait is bounded (chatCompletionPoll cadence for
// at most chatCompletionWait) and stops early when the caller disconnects;
// every non-terminal outcome falls back to the receipt. A non-nil beat is the
// wire heartbeat for an open stream (keepAliveEvery cadence).
// armStreamWrite best-effort arms a short write deadline on the stream's
// ResponseWriter (see streamWriteDeadline). A writer without deadline support
// gets no deadline, but the write-error propagation half of the fix still
// applies.
func armStreamWrite(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(streamWriteDeadline))
}

// awaitTerminal waits for a generation to reach terminal state. The beat and
// onChunk callbacks surface stream WRITE failures as errors: a failed write
// means the caller is gone or its socket is wedged and is treated exactly as
// waitClientGone (the O25 path: cancel + interrupted mark), never as a reason
// to keep the handler alive (2026-11-02 CLOSE-WAIT fd leak).
func (s *Server) awaitTerminal(r *http.Request, genID string, beat func() error, onChunk func(string) error) (Generation, waitOutcome) {
	// The fixed ceiling is the NON-STREAM caller's: it cannot see progress,
	// so after chatCompletionWait it is handed the receipt to poll. A stream
	// caller heartbeats every tick and is bounded by its own connection, the
	// drain and the terminal — a turn that thinks for twelve minutes is not
	// "still queued" (live 2026-11-02: the coder's 10-minute turn hit the
	// ceiling while running, was told to poll, retried, and ran twice).
	var deadline <-chan time.Time
	if beat == nil {
		deadline = time.After(chatCompletionWait)
	}
	tick := time.NewTicker(chatCompletionPoll)
	defer tick.Stop()
	var chunkCh chan string
	if onChunk != nil {
		chunkCh = liveChunks.sub(genID)
		defer liveChunks.unsub(genID, chunkCh)
	}
	for {
		if g, ok, _ := s.gen.get(genID); ok && g.Terminal {
			return g, waitTerminal
		}
		select {
		case d := <-chunkCh:
			if err := onChunk(d); err != nil {
				return Generation{}, waitClientGone
			}
		case <-r.Context().Done():
			return Generation{}, waitClientGone
		case <-s.draining:
			return Generation{}, waitDraining
		case <-deadline:
			return Generation{}, waitTimedOut
		case <-tick.C:
			// The the original chunks EVERY poll while a caller waits its turn
			// (queue_stream.py:183, poll_secs=0.5) — the wait never reads idle.
			if beat != nil {
				if err := beat(); err != nil {
					return Generation{}, waitClientGone
				}
			}
		}
	}
}

// requestJobCancel is the client-gone clear path (the original's
// request_job_cancel, worker_core/_queue_api.py): it clears the durable row
// through the state machine's own verbs — bounded, release-positive, never
// deleting a row and never clearing a job the execution plane may still be
// executing (INV-gateway-8 rule 5: a dead process alone does not release
// execution authority).
//
//   - prepared: the unreleased reservation is abandoned into its marked
//     terminal error `prepared_abandoned:<reason>` (INV-queue-2; the original's
//     abandon_prepared_payload_durably). Idempotent; never touches a released
//     job.
//   - queued: provably not executing (the dispatch CAS never fired), so the
//     row is cancelled in place (the original's `cancel_queued removed=...`).
//     The wire cancellation is sent too, so an in-flight offer the actor still
//     holds is dropped there (a job the queue dequeued is never run later).
//   - running: the cancellation is REQUESTED from the execution plane
//     (job.cancel — the cooperative abort at the backend transport boundary);
//     the typed cancelled result is the positive release that lands the
//     terminal (INV-queue-20). The request is one bounded attempt: if it
//     cannot be delivered the row stands until its own terminal or the boot
//     recovery's disposition — never a fake release.
//   - terminal: nothing to clear (terminal-exactly-once).
//
// It returns the delivery error of a live row's wire cancellation (nil when
// one was delivered or none was needed), so a caller's own cancel answers
// truthfully (cancel.go); the client-gone path has nobody left to tell.
func (s *Server) requestJobCancel(jobID, reason string) error {
	j, err := s.queue.Get(jobID)
	if err != nil {
		return nil // unknown or unreadable: never mint, never guess
	}
	var delivery error
	if j.IsRender() {
		return s.requestRenderCancel(j, reason)
	}
	switch j.Status {
	case queue.StatusPrepared:
		if res := s.queue.AbandonPrepared(jobID, reason); res.Err == nil {
			log.Printf("gateway: cleared prepared job=%s reason=%s (marked %s)", jobID, reason, queue.PreparedAbandonMark+reason)
		}
	case queue.StatusQueued:
		if _, cerr := s.queue.Cancel(jobID); cerr == nil {
			// A queued job never ran — its generation ownership releases with
			// the cancel (rule 5 guards RUNNING work only; 2026-10-29: a dead
			// caller's queued job otherwise blocked its own resume forever).
			if genID, ok, gerr := s.gen.genForQueueJob(jobID); gerr == nil && ok {
				_ = s.gen.markReleased(genID, float64(s.clock.Now().Unix()))
			}
			log.Printf("gateway: cleared queued job=%s reason=%s (cancelled in place)", jobID, reason)
		}
		delivery = s.sendCancel(jobID, reason) // drop any in-flight offer at the actor
	case queue.StatusRunning:
		delivery = s.sendCancel(jobID, reason)
	default:
		// done | error | cancelled: already terminal (exactly-once).
	}
	// A cancel touches this job only. The the original's descendant walk followed
	// parent_job_id; session_id is the whole conversation, so purging by it
	// killed the operator's next message sent after an ESC (live 2026-11-09).
	// Every other job of the session is cleared by its own caller's cancel.
	return delivery
}

// requestRenderCancel is the cancel's render branch (QUEUE_PLAN C.5): a queued
// render job is cancelled in place (nothing reached an executor; its claims
// on its cards are withdrawn), a running one is asked of its executor through
// the render lane (delivery succeeds: the job ends when the executor finishes
// it cancelled, or at the stall bound). Execution never ran it, so nothing is
// sent there.
func (s *Server) requestRenderCancel(j *queue.Job, reason string) error {
	switch j.Status {
	case queue.StatusQueued:
		if _, err := s.queue.Cancel(j.JobID); err == nil {
			for _, card := range j.Chain {
				if s.arb != nil {
					_ = s.arb.WithdrawQueueDemand(card, j.JobID)
				}
			}
			log.Printf("gateway: cleared queued render job=%s reason=%s (cancelled in place)", j.JobID, reason)
		}
	case queue.StatusRunning:
		if s.render.RequestCancel(j.JobID) {
			log.Printf("gateway: cancel requested render job=%s reason=%s (its executor finishes it cancelled)", j.JobID, reason)
		}
	}
	return nil
}

// sendCancel delivers one cancellation request to the execution plane through
// the wired seam. A missing seam or an unreachable peer is a refused delivery,
// reported and never claimed as done.
func (s *Server) sendCancel(jobID, reason string) error {
	if s.cancelSink == nil {
		log.Printf("gateway: cancel seam unwired; job=%s stays for its own terminal or boot recovery", jobID)
		return errCancelUnwired
	}
	if err := s.cancelSink(jobID, reason); err != nil {
		log.Printf("gateway: cancel request refused for job=%s: %v (the row stands until a positive release)", jobID, err)
		return err
	}
	log.Printf("gateway: cancel requested job=%s reason=%s (the typed cancelled result is the positive release)", jobID, reason)
	return nil
}

// The blocking surface's bounded wait (the mg3 ground truth's
// MG3_GATEWAY_TIMEOUT default: 600s — opencode's own headerTimeout is
// 600000ms, so blocking up to ten minutes is the expected client behavior).
const (
	chatCompletionWait = 600 * time.Second
	chatCompletionPoll = 250 * time.Millisecond
	// streamWriteDeadline bounds ONE stream write. A vanished client's socket
	// buffer fills with keepalives and the next write blocks; without a
	// deadline that blocked write freezes the handler inside awaitTerminal's
	// select case (starving even the wait deadline) and the socket parks in
	// CLOSE-WAIT forever — the fd exhaustion of 2026-11-02. 5s is far above
	// any real frame write and far below any client-visible stall.
	streamWriteDeadline = 5 * time.Second
)

// admit runs the admission decision. It returns the result and whether the
// request should continue (false means an error was already written).
func (s *Server) admit(r *http.Request, cr *chatRequest, w http.ResponseWriter) (admitResult, bool) {
	persona, ok := s.resolvePersonaSelector(w, cr.Persona, cr.Model)
	if !ok {
		return admitResult{}, false
	}

	// The persona-scoped LoRA policy (lora.go): strip any caller adapter
	// params, enable the persona's declared one per request. Shaped here,
	// once, before anything stores the payload.
	shaped, lerr := s.shapePersonaLora(cr.Payload, persona)
	if lerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_payload", lerr.Error())
		return admitResult{}, false
	}
	// The reasoning policy (reasoning.go): the think switch and strength
	// become the backend's own fields; a malformed value is the named 400.
	shaped, rerr := s.shapeReasoning(shaped, persona)
	if rerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", rerr.code, rerr.msg)
		return admitResult{}, false
	}
	cr.Payload = shaped

	if cr.UID != "" && !isUID(cr.UID) {
		// A present but malformed uid is a client error (the contract: 64-hex
		// when present).
		writeError(w, http.StatusBadRequest, "bad_request", upstreamInvalidUID,
			"idempotency_uid must be 64 hex")
		return admitResult{}, false
	}

	in := s.buildAdmitInput(cr, r, persona)

	// The queue owns INV-queue-1 idempotency keyed on the uid alone: an
	// existing identity is adopted (Adopted), a new one is minted.
	adm := s.admitQueue(in)
	if adm.Error != nil {
		writeAdmissionError(w, adm)
		return admitResult{}, false
	}

	// A non-idempotent enqueue accepts only the `queued` state (INV-gateway-3's
	// negative half).
	if cr.UID == "" && adm.Job.Status != queue.StatusQueued {
		writeError(w, http.StatusConflict, "admission_failed", "scoped_job_state_exists",
			"non-idempotent enqueue must be queued")
		return admitResult{}, false
	}

	// A uid'd admission releases its prepared reservation ATOMICALLY inside
	// admission — the reference's idempotent-admission contract
	// (idempotent_async.py `_admit_prepared`: prepare -> release_prepared ->
	// the released receipt; a retry that finds it already released answers
	// the durable state). The clients' receipt vocabulary accepts only
	// queued/running/done/error/cancelled and then polls a job that must be
	// runnable; an unreleased reservation would strand it forever (the
	// PREPARED surface's caller-owned release is a different protocol and is
	// untouched — this is the chat family's admission only).
	status := adm.Job.Status
	if status == queue.StatusPrepared {
		rel := s.queue.ReleasePrepared(adm.Job.JobID)
		switch rel.Kind {
		case queue.PreparedReleased, queue.PreparedAlreadyReleased, queue.PreparedTerminal:
			if rel.Job != nil {
				status = rel.Job.Status
			}
		case queue.PreparedNotPrepared:
			// The row crossed states underneath the release (a racing
			// release/terminal): read the durable truth, never guess.
			if j, jerr := s.queue.Get(adm.Job.JobID); jerr == nil {
				status = j.Status
			} else {
				writeError(w, http.StatusInternalServerError, "admission_failed", "durable_persistence_failed",
					"the idempotent reservation could not be released")
				return admitResult{}, false
			}
		default:
			// PreparedDurableFailure / any refusal: nothing was published, so
			// never answer a released receipt (the reference's
			// IdempotencyProtocolError class).
			writeError(w, http.StatusInternalServerError, "admission_failed", "durable_persistence_failed",
				"the idempotent reservation could not be released")
			return admitResult{}, false
		}
	}

	res := admitResult{
		genID:    adm.Job.JobID,
		adopted:  adm.Adopted,
		status:   status,
		priority: adm.Job.Priority,
	}

	// Record the generation row (the streaming state home, INV-gateway-8) on a
	// fresh mint; a repeat admission keeps the existing row verbatim (its
	// published prefix and result are stream state) and repairs a missing one.
	now := float64(s.clock.Now().Unix())
	s.generic.note(s.isGenericPersona(persona), persona, cr.Subject, r.UserAgent(), now)
	if _, ok, _ := s.gen.get(res.genID); !ok {
		_ = s.gen.upsert(Generation{
			GenID: res.genID, QueueJobID: adm.Job.JobID,
			Persona: persona, UID: cr.UID,
			State:     repairedGenState(status),
			CreatedTS: now, UpdatedTS: now,
		}, now)
	}
	return res, true
}

// resolvePersonaSelector applies the wire selector rule: the body `persona`
// overrides `model` as the selector, and the selector must RESOLVE to a
// registered persona (resolvePersonaName below). Unknown or absent -> 400 with
// the valid persona names in the message.
func (s *Server) resolvePersonaSelector(w http.ResponseWriter, bodyPersona, model string) (string, bool) {
	selector := bodyPersona
	if selector == "" {
		selector = model
	}
	if selector == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "unknown_persona",
			"model/persona must name a registered persona; valid personas: "+s.personaList())
		return "", false
	}
	persona := s.resolvePersonaName(selector)
	if persona == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "unknown_persona",
			selector+" is not a registered persona; valid personas: "+s.personaList())
		return "", false
	}
	return persona, true
}

// resolvePersonaName resolves one wire selector to a REGISTERED persona name,
// or "" when it resolves to none.
//
// This is the mg3 wire-naming contract the port replaces (the behavior
// spec the kernel tree: core/gateway/persona.py resolve_persona_model composed
// with the `mg3-` prefix strip in gateway/fastapi_app.py): a caller
// addresses a persona by its registered name, by its `mg3-` prefixed wire
// form (`mg3-persona-p` -> persona `persona-p`), by a provider-qualified form
// whose slash tail carries either spelling (`openai/mg3-persona-p`), in any
// case (the reference persona map is case-folded). Without this layer the
// selector gate 400s wire names the reference has served for months (the
// persona_a caption client's `mg3-persona-p` is the observed one).
//
// Candidates are tried in the reference's order: the full name, then its
// slash tail; each candidate resolves by exact registered name first, then the
// `mg3-` convention (strip the prefix when present, add it when absent).
// The reference's model-alias table and coder/persona-m substring heuristics are
// deliberately NOT ported: they map retired reference-internal spellings onto
// reference lanes this registry has no entry for, and a name that resolves to
// no registered persona is rejected by the selector gate — never guessed onto
// a lane.
func (s *Server) resolvePersonaName(selector string) string {
	raw := strings.ToLower(strings.TrimSpace(selector))
	if raw == "" {
		return ""
	}
	candidates := []string{raw}
	if i := strings.IndexByte(raw, '/'); i >= 0 {
		if tail := strings.TrimSpace(raw[i+1:]); tail != "" {
			candidates = append(candidates, tail)
		}
	}
	for _, candidate := range candidates {
		if hit := s.resolvePersonaCandidate(candidate); hit != "" {
			return hit
		}
	}
	return ""
}

// resolvePersonaCandidate applies the `mg3-` prefix convention to one
// lowercased candidate (the reference's _resolve_candidate).
func (s *Server) resolvePersonaCandidate(candidate string) string {
	if hit := s.personaByFold(candidate); hit != "" {
		return hit
	}
	if rest, ok := strings.CutPrefix(candidate, "mg3-"); ok {
		return s.personaByFold(rest)
	}
	return s.personaByFold("mg3-" + candidate)
}

// personaByFold returns the registered persona name whose lowercased spelling
// equals lower (the reference persona map is keyed case-folded). No match
// reads "" — never a guess.
func (s *Server) personaByFold(lower string) string {
	for _, name := range s.reg.PersonaNames() {
		if strings.ToLower(name) == lower {
			return name
		}
	}
	return ""
}

// personaList renders the registered persona names for rejection messages.
func (s *Server) personaList() string {
	return strings.Join(s.reg.PersonaNames(), ", ")
}

// admitQueue runs one queue admission. It is the single queue-Admit call site
// so the failure-injection seam (testseam.go, external contract tests only)
// can drive the admission decision to states the real queue will not produce
// (INV-gateway-3's "non-idempotent enqueue accepts only the queued state" NEG
// half). Production runs with the seam nil.
func (s *Server) admitQueue(in queue.AdmitInput) queue.AdmitResult {
	if s.admitSeam != nil {
		return s.admitSeam(in)
	}
	return s.queue.Admit(in)
}

// buildAdmitInput maps the request into the queue's AdmitInput. The request's
// declared priority is passed through as a proposal (INV-gateway-2: honored
// as-is by the amended ladder — it is the ruling, not re-derived); the
// selected persona supplies the default when nothing is declared. The body's
// selector (`model`/`persona`) is NOT carried: selection is by the persona
// binding (INV-execution-8); only the explicit `named_model` demand becomes
// the job's NamedModel (INV-queue-14): an opaque identity, compared, never
// interpreted. The body's `subject` is carried onto the row verbatim as the
// queue's Subject (the queue's own contract: an opaque caller label,
// routing/display only — nothing keys on it, and it is never validated).
// INV-gateway-9: the actual native session (x-opencode-session-id)
// is admitted as the advisory native-session identity; the fork-root header
// feeds session_id only.
func (s *Server) buildAdmitInput(cr *chatRequest, r *http.Request, persona string) queue.AdmitInput {
	ns := extractNativeSession(r)
	// THE R1 CLASSIFICATION (docs/BATCH_RELEASE_PLAN.md item 1): a request is
	// INTERACTIVE only if it is his coding or his chat — it carries a native
	// session (his OpenCode child, x-opencode-session-id) or a fork session
	// (his session affinity, X-Session-Id). Persona membership alone is not
	// live-chat provenance: timers use those same persona names. Every other
	// request is BATCH: it earns no warm hold (R2) — the flip cool-off, the
	// idle-flip window, the restore grace and the flip hold all stand for the
	// interactive case and are skipped for the batch case. Render admissions
	// never reach this path (their queue rows are always batch).
	interactive := interactiveSession(ns.Native, ns.Fork)
	in := queue.AdmitInput{
		UID:           cr.UID,
		Subject:       cr.Subject,
		Persona:       persona,
		Priority:      cr.Priority,
		Purpose:       "conversation.interactive",
		SessionID:     ns.Fork,
		NativeSession: ns.Native,
		NamedModel:    cr.NamedModel,
		Payload:       cr.Payload,
		Interactive:   interactive,
	}
	// INV-queue-14 demand derivation (operator law 2026-10-28: the caller's
	// model name IS the persona — the persona's pinned model is the
	// model/device axis). When the client names no model explicitly and the
	// persona's pinned model is a registered PROFILE on a profile-switched
	// target of its chain, the job names it: the named_model_not_loaded hold
	// gates wrong-model answers and its standing demand drives the profile
	// switch. A plain registered model on a load-on-grant target never names
	// (it would hold its own cold start); "current-model" personas pin a
	// non-profile model and are deliberately unaffected.
	if in.NamedModel == "" {
		if p, ok := s.reg.Persona(persona); ok {
			if m := p.Model(); m != "" {
				for _, entry := range p.CardChain() {
					if slot, ok := s.reg.Slot(entry); ok {
						if _, isProfile := slot.Profiles()[m]; isProfile {
							in.NamedModel = m
							break
						}
					}
				}
			}
		}
	}
	return in
}

// --- helpers mapping states ------------------------------------------------

// repairedGenState is the generation state written when an admission finds
// no generation row for its job (a fresh mint, or a repeat admission whose row
// is missing), from the job's durable queue status. The generation vocabulary
// is `admitted | interrupted | reattached | done` (store.go); there is no
// `running`. A job that has not run yet (prepared, queued) is `admitted`; a
// terminal job is `done`. A RUNNING job whose row is missing has lost the
// stream state that would have owned its output: nothing on this side holds
// its published prefix, so it is recorded `interrupted` (the lost-owner
// fact). `interrupted` is the state ResumableGeneration (streamresume.go)
// keys on, which is why the mapping must stay exact: the row is written
// UNreleased and with no successor, so it can never be resumed beside the
// live job.
func repairedGenState(st queue.Status) string {
	switch st {
	case queue.StatusPrepared:
		return "admitted"
	case queue.StatusQueued:
		return "admitted"
	case queue.StatusRunning:
		return "interrupted"
	default:
		return "done"
	}
}

// --- the OpenAI turn shapes (mg3's _build_chat_completion_body and
// --- _completion_body_as_sse_chunks, gateway/__main__.py) ------------------

// chatCompletion is the pinned chat.completion response body: the member set
// the wire contract names (id, object, created, model, choices[].message
// {role, content, reasoning_content when present, tool_calls when present},
// choices[].finish_reason, usage).
type chatCompletion struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []chatCompletionChoice `json:"choices"`
	Usage   chatUsage              `json:"usage"`
}

type chatCompletionChoice struct {
	Index        int                 `json:"index"`
	FinishReason string              `json:"finish_reason"`
	Message      chatResponseMessage `json:"message"`
}

type chatResponseMessage struct {
	Role             string          `json:"role"`
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        json.RawMessage `json:"tool_calls,omitempty"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// completedTurn projects one completed run into the pinned chat.completion
// body. result is the stored result — the backend's retained chat.completion
// body (slot.ParseCompletion keeps it verbatim) — and promptEst is the
// estimated prompt size (estimatePrompt) used only for mg3's
// estimated-usage fallback when the stored body reports no usage. A result
// that is not a completion body, carries no choice, or carries no finish
// reason (the backend never ended the turn — the producer's answer rule,
// slot.ParseCompletion, 2026-11-14) is a NAMED failure — never a fabricated
// turn and never a fabricated `stop`.
func completedTurn(genID, result string, promptEst int) (chatCompletion, error) {
	var comp chatCompletion
	if err := json.Unmarshal([]byte(result), &comp); err != nil {
		return chatCompletion{}, fmt.Errorf("the stored result is not a chat.completion body: %w", err)
	}
	if len(comp.Choices) == 0 {
		return chatCompletion{}, errors.New("the stored result carries no completion choice")
	}
	if comp.ID == "" {
		comp.ID = "chatcmpl-" + genID
	}
	if comp.Object == "" {
		comp.Object = "chat.completion"
	}
	if comp.Model == "" {
		comp.Model = "local"
	}
	choice := &comp.Choices[0]
	if choice.FinishReason == "" {
		return chatCompletion{}, errors.New("the stored result carries no finish reason")
	}
	if choice.Message.Role == "" {
		choice.Message.Role = "assistant"
	}
	if comp.Usage.PromptTokens <= 0 || comp.Usage.CompletionTokens <= 0 {
		// mg3's estimated-usage fallback: ~1 token per 4 chars, bounded
		// below at 1 for a non-empty string.
		comp.Usage.PromptTokens = maxInt(comp.Usage.PromptTokens, promptEst)
		comp.Usage.CompletionTokens = maxInt(comp.Usage.CompletionTokens,
			estimateText(choice.Message.Content))
		comp.Usage.TotalTokens = comp.Usage.PromptTokens + comp.Usage.CompletionTokens
	}
	return comp, nil
}

// completionSSEChunks re-encodes a finished chat.completion as the synthetic
// two-chunk SSE (mg3's coder de-stream): a head chunk carrying the answer
// delta (role, content, reasoning_content, tool_calls re-indexed with their
// OpenAI `index`) and a tail chunk carrying finish_reason and usage. The
// framing and the [DONE] terminator are writeSSE's (one owner).
func completionSSEChunks(comp chatCompletion) (string, error) {
	choice := comp.Choices[0]
	delta := map[string]any{"role": choice.Message.Role}
	if choice.Message.Content != "" {
		delta["content"] = choice.Message.Content
	}
	if choice.Message.ReasoningContent != "" {
		delta["reasoning_content"] = choice.Message.ReasoningContent
	}
	if len(choice.Message.ToolCalls) > 0 {
		var calls []json.RawMessage
		if err := json.Unmarshal(choice.Message.ToolCalls, &calls); err != nil {
			return "", fmt.Errorf("the stored tool_calls are not an array: %w", err)
		}
		indexed := make([]map[string]any, 0, len(calls))
		for i, raw := range calls {
			var tc map[string]any
			if err := json.Unmarshal(raw, &tc); err != nil {
				return "", fmt.Errorf("the stored tool_calls[%d] is not an object: %w", i, err)
			}
			tc["index"] = i
			indexed = append(indexed, tc)
		}
		delta["tool_calls"] = indexed
	}
	base := map[string]any{
		"id": comp.ID, "object": "chat.completion.chunk",
		"created": comp.Created, "model": comp.Model,
	}
	head := map[string]any{}
	for k, v := range base {
		head[k] = v
	}
	head["choices"] = []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}}
	tail := map[string]any{}
	for k, v := range base {
		tail[k] = v
	}
	tail["choices"] = []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": choice.FinishReason}}
	tail["usage"] = comp.Usage
	hb, err := json.Marshal(head)
	if err != nil {
		return "", err
	}
	tb, err := json.Marshal(tail)
	if err != nil {
		return "", err
	}
	return string(hb) + "\n" + string(tb), nil
}

// estimatePrompt is mg3's estimated prompt token count (its
// _est_tokens_messages): the sum of estimateText over the message contents.
func estimatePrompt(messages []chatMessage) int {
	total := 0
	for _, m := range messages {
		total += estimateText(m.Content)
	}
	return total
}

// estimateText is mg3's lightweight usage estimate (its _est_tokens_text):
// ~1 token per 4 chars, at least 1 for a non-empty string.
func estimateText(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	return maxInt(1, (len(s)+3)/4)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// interactiveSession uses admission provenance, never persona membership or
// priority: timers can name the same persona as a human conversation.
func interactiveSession(native, fork string) bool { return native != "" || fork != "" }
