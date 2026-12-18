package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Server is the gateway HTTP ingress (INV-gateway-1: the single door for LLM
// traffic). It owns no GPU, no lease, no backend port; every request enters
// here and hands work to the durable queue. The OpenAI-compatible chat surface
// is the wire; the async receipt and lease surfaces are redesigned for v1.
type Server struct {
	reg   *config.Registry
	queue *queue.Queue
	arb   *arbiter.Arbiter
	gen   *store
	clock Clock
	// generic counts admissions under a generic (model-key) persona name
	// (genericpersona.go).
	generic genericPersonas

	// draining closes when the process is shutting down (Drain): every
	// blocking chat wait ends IN-BAND with the retryable gateway_restarting
	// frame while its run keeps executing — the caller re-attaches to the
	// same generation on its retry (INV-gateway-8 restart case). Closed
	// exactly once; nil never happens (New makes it).
	draining  chan struct{}
	drainOnce sync.Once

	// admitSeam, when set, replaces the queue's Admit call (failure-injection
	// seam for external contract tests; nil in production). See testseam.go.
	admitSeam func(queue.AdmitInput) queue.AdmitResult
	// profiles is the reported profile truth the status surface projects
	// (GET /api/gpu/status `profiles`, status.go). Optional: nil means no
	// report source is wired and the status reads "no report" — never
	// invented warmth. Production wires the stream-fed ReportedProfiles
	// through SetProfiles.
	profiles ProfileSnapshotter
	// wakeSink, when set, delivers a remote-slot wake demand to the execution
	// plane's wake seam (the named slot actor's authenticated Wake,
	// INV-execution-10 — the recovery machinery that loads the remote
	// backend). Production wires the stream-outbox sender (the runtime.wake
	// event over the D15 stream — core/cmd/mg3-control/wiring.go's wakeSender); a
	// nil sink is the composition-unwired state and the wake route answers
	// fail-closed 503 wake_unavailable (never a fake success).
	wakeSink func(slot string) error
	// stopSink/startSink, when set, deliver the Device-A lifecycle route family's
	// stop/start demands to the execution
	// plane's device control channel (the disclosed runtime.stop /
	// runtime.start events — stream_listener.go's SendRuntimeStop /
	// SendRuntimeStart seams). Production wires them from the same stream
	// outbox (wiring.go); a nil sink is the composition-unwired state and the
	// route answers fail-closed 503 (never a fake stopped/started).
	stopSink  func(slot string) error
	startSink func(slot string) error
	// restartSink, when set, delivers a config-driven resident restart demand to
	// the execution plane's Manager.Restart verb (the disclosed runtime.restart
	// event — stream_listener.go's SendRuntimeRestart seam). Production wires it
	// from the same stream outbox (wiring.go); a nil sink is the
	// composition-unwired state and the route answers fail-closed 503 (never a fake
	// restored).
	restartSink func(wire.RuntimeRestart) error
	// reach, when set, is the wake receipt's read of the stream listener's
	// unreachable entry hold (EntryReachability): the profile surface keeps
	// a remote entry's loaded identity while its endpoint is dark, so the
	// receipt never reads ready from it alone. Production wires the stream
	// listener through SetEntryReachability; nil reads every entry reachable.
	reach EntryReachability
	// lifecycle, when set, is the stop/start routes' read of the stream
	// listener's correlated lifecycle results (the execution plane's actor's device-transition proof or refusal — review 2026-12-11 blocker 1) and its outstanding-offer mark truth (the
	// drain/idle guard's fence against an offer in flight). Production wires the
	// stream listener through SetLifecycleResults; nil reads no result (the
	// routes answer the submission receipt only, the pre-repair behavior).
	lifecycle LifecycleResults
	// restartResultsR, when set, is the restart route's read of the stream
	// listener's correlated restart results: the execution plane's Manager.Restart
	// reports the drain proof `restored` or the named refusal, and the route reads
	// it so the caller reads restored or the refusal instead of only a submission
	// receipt. Production wires the stream listener through SetRestartResults; nil
	// reads no result (the route answers the submission receipt only).
	restartResultsR RestartResults
	// decisionSink, when set, forwards the arbiter's runtime decision records
	// (Result.Grant — the D15 runtime.grant event's source) into the
	// control->execution transport outbox (lease.go's forwardDecision). It is
	// nil in tests that exercise the lease wire alone; production wires the
	// stream listener's SendDecision in core/cmd/mg3-control/wiring.go.
	decisionSink func(wire.RuntimeGrant) error
	// cancelSink, when set, delivers a client-gone cancellation request to the
	// execution plane (the original's request_job_cancel with its reason):
	// production wires the stream listener's SendCancel (the job.cancel frame;
	// the actor's cooperative abort lands the typed cancelled result). nil is
	// the unwired state and a running job is then left for its own terminal or
	// the boot recovery's disposition — never cleared without a positive
	// release.
	cancelSink func(jobID, reason string) error
	// render is the render lane (render_lane.go): the
	// render executors' offer channel and the state behind the render
	// routes. New builds it over the same queue and arbiter; the composition
	// hands it to the stream listener (the pumps' seam), the profile truth
	// and its sweeper.
	render *RenderLane
}

// Options configures a Server.
type Options struct {
	// GenStorePath is the durable generation store path (default in /var/lib).
	GenStorePath string
	// Clock is the injected clock (default: wall clock). Optional.
	Clock Clock
	// WakeSink delivers a remote-slot wake demand to the execution plane's
	// wake seam (optional; production wires the stream-outbox sender — the
	// runtime.wake event, core/cmd/mg3-control/wiring.go — tests inject). nil
	// means the wake route answers fail-closed 503 (never a fake success).
	WakeSink func(slot string) error
	// DecisionSink forwards the arbiter's runtime decision records (the lease
	// API's Result.Grant) into the control->execution transport (optional;
	// production wires the stream listener's SendDecision — the arbiter's
	// decision sink — tests inject). nil means decisions are not forwarded;
	// the lease answer itself never depends on this seam.
	DecisionSink func(wire.RuntimeGrant) error
	// CancelSink delivers a client-gone cancellation request to the execution
	// plane (optional; production wires the stream listener's SendCancel — the
	// job.cancel frame — in core/cmd/mg3-control/wiring.go). It is the clear path's
	// running-job half: the cooperative abort's typed cancelled result is the
	// positive release. nil means no request is sent and the row stands until
	// its own terminal or the boot recovery.
	CancelSink func(jobID, reason string) error
	// StopSink/StartSink deliver the Device-A lifecycle route family's stop/start
	// demands (optional — production wires the stream listener's SendRuntimeStop / SendRuntimeStart in core/cmd/mg3-control/wiring.go). nil means the routes answer fail-closed
	// 503 (never a fake stopped/started).
	StopSink  func(slot string) error
	StartSink func(slot string) error
	// RestartSink delivers a config-driven resident restart demand to the execution
	// plane's Manager.Restart verb (optional — production wires the stream listener's
	// SendRuntimeRestart in core/cmd/mg3-control/wiring.go). nil means the route
	// answers fail-closed 503 (never a fake restored).
	RestartSink func(wire.RuntimeRestart) error
}

// New composes a Server on the validated registry, queue, arbiter and durable
// generation store.
func New(reg *config.Registry, q *queue.Queue, a *arbiter.Arbiter, opts Options) (*Server, error) {
	gs, err := openGenStore(opts.GenStorePath)
	if err != nil {
		return nil, err
	}
	c := opts.Clock
	if c == nil {
		c = realClock{}
	}
	s := &Server{
		reg:          reg,
		queue:        q,
		arb:          a,
		gen:          gs,
		clock:        c,
		draining:     make(chan struct{}),
		wakeSink:     opts.WakeSink,
		stopSink:     opts.StopSink,
		startSink:    opts.StartSink,
		restartSink:  opts.RestartSink,
		decisionSink: opts.DecisionSink,
		cancelSink:   opts.CancelSink,
	}
	s.render = newRenderLane(reg, q, a, c, s.callArbiter)
	q.SetRenderMetrics(s.render) // the metrics read's render block 
	return s, nil
}

// RenderLane is the server's render lane, for the composition: the stream
// listener's render channel (SetRenderLane), the profile truth's render
// runtime (ReportedProfiles.SetRenderRuntime), the start's Rebuild and the
// sweeper (Run).
func (s *Server) RenderLane() *RenderLane { return s.render }

// Drain begins the shutdown of the chat door (FINISH_PLAN 1.4 — a stream in
// flight survives a restart): every blocking wait returns waitDraining and
// answers its caller in-band with `gateway_restarting`, a RETRYABLE terminal
// that cancels nothing — the run keeps executing on the execution plane,
// its result lands through the stream paths after the restart (boot recovery
// re-adopts it), and the caller's retry of the same identity adopts the same
// generation (INV-queue-1). Idempotent. The HTTP server's Shutdown then finds
// its connections idle instead of killing them after its grace.
// Draining reports whether Drain has been called: the process is on its way
// out and must not read as ready to a probe (the readiness gate a resuming
// caller consults between re-attach attempts — 2026-11-02: six retries burned
// in under a second against a draining process whose /healthz still said ok).
func (s *Server) Draining() bool {
	select {
	case <-s.draining:
		return true
	default:
		return false
	}
}

// Responsive returns once the arbiter's lock could be taken: the stall watch's
// liveness proof (2026-11-25: the lock starved 49 min while /healthz said ok).
func (s *Server) Responsive() { s.arb.Responsive() }

func (s *Server) Drain() {
	s.drainOnce.Do(func() { close(s.draining) })
}

// Handler returns the chi HTTP handler (INV-gateway-1: the single ingress).
//
// Every route is registered from the ONE route table (authz.go): a declared
// route with no handler denies every caller (default deny), and no route
// exists outside the table. There is no authentication layer — the 2026-10-28
// operator ruling made every route open to any loopback caller. The contract
// test walks this router and asserts it matches routePolicies exactly.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	for _, p := range routePolicies {
		p := p
		h := s.routeHandler(p.name)
		for _, m := range p.methods {
			r.Method(m, p.pattern, h)
		}
	}

	// INV-gateway-1: nothing else is a door. An unknown path is 404, so no
	// consumer can reach a backend/lease/queue port directly.
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "not_found", "no such route")
	})
	return r
}

// routeHandler returns the handler for a declared route name. A declared
// policy with no handler denies every caller (default deny): the route stays a
// closed door until its handler exists, never an open one.
func (s *Server) routeHandler(name string) http.HandlerFunc {
	switch name {
	case routeChat:
		return s.handleChat
	case routeChatAsync:
		return s.handleChatAsync
	case routeJobStatus:
		return s.handleJobStatus
	case routeQueue:
		return s.handleQueueOverview
	case routeQueueRows:
		return s.handleQueueRows
	case routeQueueMetrics:
		return s.handleQueueMetrics
	case routeQueueDrain:
		return s.handleQueueDrain
	case routeCardLock:
		return s.handleCardLock
	case routeLease:
		// The GPU lease surface is thin over the arbiter's exported
		// Acquire/Renew/Release (lease.go).
		return s.handleLease
	case routeLeaseStatus:
		// The lease status read is its own GET surface (gpustatus.go): a GET
		// carries no action body and is never served by the lease action
		// decoder.
		return s.handleGPUStatus
	case routeResume:
		return s.handleResume
	case routeCancel:
		return s.handleCancel
	case routeGeneration:
		return s.handleGenerationReplay
	case routeWake:
		return s.handleWake
	case routeDeviceStop:
		return s.handleDeviceStop
	case routeDeviceStart:
		return s.handleDeviceStart
	case routeDeviceStatus:
		return s.handleDeviceStatus
	case routeRestart:
		return s.handleRestart
	case routePreparedPrepare:
		return s.handlePreparedPrepare
	case routePreparedReplace:
		return s.handlePreparedReplace
	case routePreparedRelease:
		return s.handlePreparedRelease
	case routePreparedAbandon:
		return s.handlePreparedAbandon
	case routePreparedWait:
		return s.handlePreparedWait
	case routeRenderJobs:
		return s.handleRenderJobs
	case routeRenderNext:
		return s.handleRenderNext
	case routeRenderProgress:
		return s.handleRenderProgress
	case routeRenderFinish:
		return s.handleRenderFinish
	}
	return func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, "forbidden", "no_route_policy",
			"route has no declared handler")
	}
}

// --- shared request decoding (untrusted wire boundary) ---------------------

// chatRequest is the OpenAI-compatible chat request body (streaming or not).
//
// Model is the base selector: it names a PERSONA. The optional body Persona
// overrides it as the selector (the wire contract's `persona`); the selector
// must resolve to a registered persona (admission.go resolvePersonaSelector).
// NamedModel (optional) is the explicit profile demand: when present it is the
// model the job deliberately names (INV-queue-14) — an opaque pass-through,
// never validated against the registry. Subject (optional) is the caller's
// opaque label (the queue's Subject, INV-queue-1's "carried through
// untouched; routing/display only"): the wire passes it verbatim (the Python
// client's OpenAI body is extra="allow"), the admission carries it onto the
// durable row and the queue-rows read (queuerows.go) reveals it (the shadow
// wall shows the caller, not the model alias the persona names). Empty = the
// caller declared no label.
type chatRequest struct {
	Model      string          `json:"model"`
	Messages   []chatMessage   `json:"messages"`
	Stream     bool            `json:"stream"`
	Priority   *int            `json:"priority"`
	Persona    string          `json:"persona"`
	UID        string          `json:"idempotency_uid"`
	NamedModel string          `json:"named_model"`
	Subject    string          `json:"subject"`
	Payload    json.RawMessage `json:"_raw"` // the full body (kept verbatim)
}

// chatMessage is one message element. ToolCalls is the assistant message's
// structured tool history (the OpenAI tool_calls array), kept verbatim so the
// typed ingress vocabulary carries the wire's real message shape: OpenCode
// turns carry tool history and stripping it would break agent sessions
// (INV-gateway-10 — tool history is always replayed; only the ephemeral
// thinking channel is stripped at admission, ingress.go).
type chatMessage struct {
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
}

// drainBodyEOF drives the request body to EOF once the decoder has the value.
// net/http starts its client-disconnect detection (registerOnHitEOF ->
// startBackgroundRead -> r.Context() cancellation) only after the body hits
// EOF: a handler that decodes the value and stops never learns its client went
// away, so a long wait would hold a dead request for its full bound and never
// trigger the clear path. The body is already bounded by the MaxBytesReader
// each decode site wraps it in; io.ReadAll-based decoders need no drain (they
// read to EOF themselves).
func drainBodyEOF(r *http.Request) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
}

// maxRequestBodyBytes is the one request-body bound of every body-reading
// route (chat, prepared, lease): the reference's MAX_REQUEST_BODY_BYTES
// default (, 10 MiB). The vision QC clients
// legitimately exceed the old 1 MiB cap — their `messages` carry base64 image
// blocks — and the prepared surface stores the same chat-shaped worker
// payload, so one bound serves both; the lease body shares it.
const maxRequestBodyBytes = 10 << 20

// writeBodyTooLarge answers an over-bound body with the typed 413 the clients
// classify on (`request_body_too_large`, persona_a's _TERMINAL_REQUEST_CODES).
func writeBodyTooLarge(w http.ResponseWriter) {
	writeError(w, http.StatusRequestEntityTooLarge, "bad_request", "request_body_too_large",
		fmt.Sprintf("request body too large (max %d bytes)", maxRequestBodyBytes))
}

// decodeChatRequest decodes one chat request within the body-size bound;
// members it does not read are ignored (docs/contracts/gateway.md "everything
// else in the request is ignored").
// The body-admission rules are the reference's (decode_json_object + read_bounded_json_body): the typed rejection codes the
// clients classify on — `request_body_too_large` (413) over the bound,
// `invalid_json` (400) for malformed JSON or a valid non-object — and the
// reference's double-encoded-object compatibility (a JSON string whose
// contents are a JSON object is unwrapped).
func decodeChatRequest(w http.ResponseWriter, r *http.Request) (*chatRequest, bool) {
	body, ok := decodeChatBody(w, r)
	if !ok {
		return nil, false
	}
	var cr chatRequest
	cr.Model = stringField(body, "model")
	cr.Stream = boolField(body, "stream")
	cr.Persona = stringField(body, "persona")
	// `idempotency_uid` rides `meta` (the reference's idempotency_uid_from_body, — that is where the clients write it); the top-level
	// key is this port's accepted fallback spelling. A meta uid that is PRESENT
	// but not a string is the named rejection (the reference's
	// `idempotency_uid_invalid`), never a silent absent; the 64-hex shape is
	// validated at admission.
	uid, ok := metaUIDField(w, body)
	if !ok {
		return nil, false
	}
	if uid == "" {
		uid = stringField(body, "idempotency_uid")
	}
	cr.UID = uid
	cr.NamedModel = stringField(body, "named_model")
	// `subject` is the caller's opaque label (the queue's Subject, carried
	// through untouched; the admission passes it to buildAdmitInput). The
	// stored payload keeps the body verbatim (INV-gateway-5 binds the raw
	// bytes, not the struct), so decoding it here adds nothing to the digest.
	cr.Subject = stringField(body, "subject")
	// R3 (O33): the caller's batch hint
	// (`{"batch": {"id": "...", "more": true}}`) is parsed and validated at
	// admission — the object must be a JSON object with at most the keys
	// `id` (a spec-shaped batch identity, the wire's Batch id grammar —
	// display/log only, never keyed on) and `more` (a boolean). A wrong
	// shape is a named 400, never a silent drop (a dropped hint would
	// quietly make the R2 rule apply where the caller expected its model to
	// stay warm for the gap). The body itself keeps the key verbatim in the
	// admitted payload (cr.Payload, the full body), so the execution plane's
	// lease acquire reads it back off the payload — the acquire's disclosed
	// `batch` key (wire.LeaseAcquire.Batch) is what the arbiter's more-gap
	// then consumes (Request.Batch; the latest per card+model, arbiter's
	// batchMoreReq).
	if _, ok := decodeBatchHint(w, body); !ok {
		return nil, false
	}
	prio, ok := declaredPriority(w, body)
	if !ok {
		return nil, false
	}
	cr.Priority = prio
	// INV-gateway-10: normalize assistant history at admission — BEFORE the
	// body is bound into the identity digest and the durable payload — so no
	// reasoning field reaches a backend render while tool history rides
	// unchanged (ingress.go owns the rebuild). A malformed assistant
	// tool_calls value is the named rejection, never a silent drop.
	normalized, nerr := normalizeHistoryMessages(body["messages"])
	if nerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_tool_calls", nerr.Error())
		return nil, false
	}
	if _, hasMessages := body["messages"]; hasMessages {
		body["messages"] = normalized
	}
	// `stream` is the caller's DELIVERY preference (cr.Stream — honored at the
	// response as the synthetic SSE replay); the stored RUN is always a
	// completed turn — mg3's coder de-stream: the backend is asked
	// non-stream and the gateway re-encodes the answer (a streamed backend
	// response would not be a retained chat.completion body to replay).
	if cr.Stream {
		body["stream"] = json.RawMessage("false")
	}
	cr.Messages = decodeMessages(body["messages"])
	cr.Payload = json.RawMessage(marshalField(body))
	// IDEMPOTENT TURN IDENTITY (INV-queue-1, the original's
	// coder_stream_job_id — 2026-11-01: the live OpenCode bodies
	// carry NO _latency_class/session_id marker, so the marker-gated form
	// never fired and every transport retry minted a duplicate generation —
	// one turn queued five corpses whose wait-claims starved the live run).
	// TurnUID remains MARKER-GATED (streamresume.go — the generalized
	// body-identity form was reverted 2026-11-01 after the persona_a incident):
	// it derives a uid only for the interactive-coder class (`_latency_class`
	// + non-empty `session_id`). For any other uid-less body — the live
	// OpenCode bodies included — the body is NOT its identity:
	// deriveJobID (queue/admission.go) mints a fresh random suffix per
	// submit, so a byte-identical retry mints a NEW durable job (INV-queue-1
	// does not hold for those callers). An intentional duplicate submit
	// separates itself with its own meta.idempotency_uid (the existing
	// contract).
	if cr.UID == "" {
		if derived, ok := TurnUID(cr.Payload); ok {
			cr.UID = derived
		}
	}
	// Validate minimal shape: at least one message. The selector (persona else
	// model) is validated at admission (resolvePersonaSelector), whose 400
	// names the valid personas.
	if len(cr.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "messages is required")
		return nil, false
	}
	return &cr, true
}

// decodeBatchHint parses and validates the chat body's optional `batch`
// object (R3). It is the admission's
// request-shape check, the same class as declaredPriority / metaUIDField: a
// PRESENT value whose shape is wrong is a named 400, never a silent absent —
// a silently dropped `more: true` would make the R2 rule apply at the job
// boundary where the caller expected its model to stay warm for the gap.
//
// The object is the acquire body's disclosed `batch` key (shared/spec/
// lease.json AcquireRequest.batch, wire.LeaseAcquire.Batch), so it accepts
// at most the two keys it governs: `id` (a spec-shaped batch identity — the
// wire's id grammar, display/log only, never keyed on) and `more` (a
// boolean). Absent = no hint (the R2 rule applies at the job boundary),
// which is the caller's own choice, not a validation failure.
func decodeBatchHint(w http.ResponseWriter, obj map[string]json.RawMessage) (wire.Batch, bool) {
	raw, ok := obj["batch"]
	if !ok || string(raw) == "null" {
		return wire.Batch{}, true // absent: no hint (R2 at the job boundary)
	}
	var o struct {
		ID   *string `json:"id"`
		More *bool   `json:"more"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_batch",
			"batch must be an object {\"id\": <string>, \"more\": <boolean>}")
		return wire.Batch{}, false
	}
	// The closed key set (the spec's additionalProperties:false governs
	// exactly id/more): a third key is the shape error, never a silent
	// ignore (a typo'd key would otherwise read as "no hint").
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_batch",
			"batch must be a JSON object")
		return wire.Batch{}, false
	}
	for k := range keys {
		if k != "id" && k != "more" {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_batch",
				"batch carries the keys \"id\" and \"more\" only (unknown key \""+k+"\")")
			return wire.Batch{}, false
		}
	}
	if o.ID != nil && !wire.ValidBatchID(*o.ID) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_batch_id",
			"batch.id must be a 1-128 char opaque identity (alphanumerics, dash, underscore, dot, colon)")
		return wire.Batch{}, false
	}
	b := wire.Batch{}
	if o.ID != nil {
		b.ID = *o.ID
	}
	if o.More != nil {
		b.More = *o.More
	}
	return b, true
}

// decodeChatBody reads and decodes one request body under the request-body
// bound, applying the reference's body-admission rules (decode_json_object + read_bounded_json_body). The typed rejections are the
// codes the clients classify on (persona_a's _TERMINAL_REQUEST_CODES):
// `request_body_too_large` (413) when the body exceeds maxRequestBodyBytes, and
// `invalid_json` (400) for malformed JSON or a valid non-object. The
// reference's double-encoded-object compatibility is kept: a JSON string
// whose contents are a JSON object is unwrapped (decode_json_object does the
// same for its legacy adapters). An empty body decodes as `{}` exactly as the
// reference admits it, and the caller's own shape checks reject it.
func decodeChatBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	// ReadAll reaches EOF itself, so a client that goes away mid-wait cancels
	// the request context (the clear path's trigger — drainBodyEOF's job on a
	// streaming decode path).
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w)
		} else {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_json", "malformed JSON request body")
		}
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]json.RawMessage{}, true // the reference admits an empty body as {}
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		// The reference's double-encoded-object compatibility: a JSON string
		// whose contents are a JSON object is unwrapped before the
		// non-object rejection (decode_json_object).
		var wrapped string
		if werr := json.Unmarshal(raw, &wrapped); werr == nil {
			body = nil
			if ierr := json.Unmarshal([]byte(wrapped), &body); ierr != nil || body == nil {
				writeError(w, http.StatusBadRequest, "bad_request", "invalid_json",
					"request body must be a JSON object")
				return nil, false
			}
			return body, true
		}
		// Malformed JSON and valid non-objects are the reference's two
		// invalid_json rejections, named apart.
		if !json.Valid(raw) {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_json", "malformed JSON request body")
		} else {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_json",
				"request body must be a JSON object")
		}
		return nil, false
	}
	return body, true
}

// --- shared response helpers ----------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// errorEnvelope is the wire error body: the reference shape
// (`{"error": {...}}` — the mg3 error contract) is
// served under the `error` member, with the same members ALSO carried flat at
// the top level. The flat half is not decoration: mg3's own Python wire stack
// (mg3_shared.wire.client `_error_from` — the live the converse callers callers' typed
// error parser) demonstrably reads the top-level `code`/`upstream_code`/
// `message` on these same routes and classifies a body without a top-level
// `code` as a protocol fault, so the clean cut would break a port consumer.
// One body serves both readers (the sanctioned dual-emit); the flat half is
// the deletable one once that parser unwraps `error`.
type errorEnvelope struct {
	wire.AdmissionError
	Error wire.AdmissionError `json:"error"`
}

// writeError writes a JSON error envelope (the dual-emit shape above). The
// code is the stable public code for the error (admission_failed for a
// rejected enqueue, INV-gateway-7; other codes for auth/not-found/bad-
// request); upstream_code carries the sanitized precise rejection when
// present (INV-gateway-7).
// sseStreamError ends an ALREADY-COMMITTED SSE stream with the in-band error
// object and the [DONE] terminator — never a fabricated completion: the stream
// reports the named failure and the job stays pollable on its receipt route.
func sseStreamError(w http.ResponseWriter, code, msg string) {
	// Bound this terminal write too (the 2026-11-02 CLOSE-WAIT leak): even a
	// final frame must never block a handler on a wedged socket.
	armStreamWrite(w)
	e := wire.AdmissionError{Code: code, UpstreamCode: wire.UpstreamSanitize(code), Message: msg}
	b, err := json.Marshal(errorEnvelope{AdmissionError: e, Error: e})
	if err != nil {
		return
	}
	_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
	_, _ = io.WriteString(w, "data: "+sseDone+"\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeError(w http.ResponseWriter, status int, code, upstreamCode, message string) {
	up := wire.UpstreamSanitize(upstreamCode)
	e := wire.AdmissionError{Code: code, UpstreamCode: up, Message: message}
	writeJSON(w, status, errorEnvelope{AdmissionError: e, Error: e})
}

func nullStringArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- remote-slot wake (docs/contracts/gateway.md) --------------------------

// wakeReceipt is the wake route's receipt — the THE ORIGINAL vocabulary, byte-shape
// parity with the deployed wake bridge (mg3 gateway_wakeup + the Device-A slot actor's request_wakeup: states are the closed {pending, ready, blocked}; `profile` is named ONLY on ready; `code` names a refusal or a wait reason). The
// caller's exit condition (the agent plane/opencode/device.js) is exactly
// `200 {"state":"ready","profile":<one of the launcher profiles>}` and it
// LOOPS on every `{"state":"pending",…}` receipt — so a receipt that never
// reads ready strands the caller (the pre-change `{"state":"pending","slot":…}`
// shape did exactly that: 2026-10-29 wiring-audit, RECODED WRONG).
type wakeReceipt struct {
	State   string `json:"state"`
	Profile string `json:"profile,omitempty"`
	Code    string `json:"code,omitempty"`
	Slot    string `json:"slot,omitempty"`
}

// launcherProfileNames is this route's profile vocabulary: the registered
// launcher profile names the caller's wake exit condition checks verbatim
// (the agent plane/opencode/device.js's launcher-profile list — the
// config/launchers.json registry keys). Identities are opaque data
// (INV-config-5): the set is read from the config registry
// (Registry.LauncherProfileNames — values are data, never compiled into Go;
// adding or renaming a profile is a config edit), membership-checked, never
// interpreted, and a reported identity resolves to a vocabulary name by
// SHARED ARTIFACT PATH through the config registry (the same model artifact
// registered under both the runtime key and the launcher profile name — the
// registry's alias idiom).

// launcherProfileFor resolves the reported loaded identity to the launcher
// profile name the wake receipt must name. The direct form (the reported
// identity already IS a launcher profile name — the profiled-entry
// vocabulary, plane/profile.go entryProfile) passes through; the profile-free
// form reports the slot's registered runtime key (e.g. `model-o.device-a`) and
// resolves by shared artifact path. No match reads "" — never a guess.
func (s *Server) launcherProfileFor(loaded string) string {
	if loaded == "" {
		return ""
	}
	for _, name := range s.reg.LauncherProfileNames() {
		if loaded == name {
			return loaded
		}
	}
	m, ok := s.reg.Model(loaded)
	if !ok || m.Path() == "" {
		return ""
	}
	for _, name := range s.reg.LauncherProfileNames() {
		if n, ok := s.reg.Model(name); ok && n.Path() != "" && n.Path() == m.Path() {
			return name
		}
	}
	return ""
}

// writeWake writes one wake receipt at the given status.
func writeWake(w http.ResponseWriter, status int, r wakeReceipt) {
	writeJSON(w, status, r)
}

// handleWake serves POST /v1/runtime/{slot}/wake: the wake demand for a
// configured remote slot (INV-config-8's `wake` seam, the mg3 equivalent of
// the deployed wake bridge /v1/runtime/device-a/wake).
//
// The receipt speaks the original vocabulary (wakeReceipt): the `{}` body
// contract and the fail-closed seam behavior are unchanged — an unwired or
// refused seam answers PENDING (503), never a fake ready; the READY truth is
// the reported profile surface (the route invents no readiness): when the
// reporting plane is ready and the slot's entry positively serves a launcher
// profile, the receipt names it and the caller exits its wait. This
// deployment has no authentication (operator ruling 2026-10-28), so the
// the original's `wake_requires_auth` arm has no counterpart here.
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	if !decodeWakeBody(w, r) {
		return
	}
	name := chi.URLParam(r, "slot")
	slot, ok := s.reg.Slot("remote-" + name)
	if !ok {
		writeWake(w, http.StatusNotFound, wakeReceipt{State: "blocked", Code: "unknown_slot"})
		return
	}
	if s.wakeSink == nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "wake_seam_unwired", Slot: slot.Name()})
		return
	}
	if err := s.wakeSink(slot.Name()); err != nil {
		writeWake(w, http.StatusServiceUnavailable, wakeReceipt{
			State: "pending", Code: "wake_refused", Slot: slot.Name()})
		return
	}
	// A dark endpoint is not ready whatever identity the profile surface
	// still carries for it (the probe preserves the identity while the
	// endpoint is unobservable): the receipt names the entry hold's cause and
	// the caller keeps waiting.
	if s.reach != nil && s.reach.EntryUnreachable("remote-"+name) {
		writeWake(w, http.StatusOK, wakeReceipt{
			State: "pending", Code: causeUnreachable, Slot: slot.Name()})
		return
	}
	// The wake demand is delivered; the readiness truth is the reported
	// profile surface — never invented warmth (the surface reads "no report"
	// at boot and after a departed peer).
	if s.profiles != nil {
		if rep := s.profiles.Snapshot(); rep.Reported && rep.Ready {
			if profile := s.launcherProfileFor(rep.Loaded["remote-"+name]); profile != "" {
				writeWake(w, http.StatusOK, wakeReceipt{
					State: "ready", Profile: profile, Slot: slot.Name()})
				return
			}
		}
	}
	writeWake(w, http.StatusOK, wakeReceipt{
		State: "pending", Code: "profile_not_loaded", Slot: slot.Name()})
}

// EntryReachability is the wake receipt's one read of the entry holds
// (entryhold.go): whether the execution plane's last profile.state lists the
// entry's endpoint unreachable. *StreamListener implements it.
type EntryReachability interface {
	EntryUnreachable(entry string) bool
}

// SetEntryReachability wires the wake receipt's reachability read.
func (s *Server) SetEntryReachability(r EntryReachability) { s.reach = r }

// LifecycleResults is the stop/start routes' read of the stream listener's
// correlated lifecycle results and its outstanding-offer mark truth (Reviewer review 2026-12-11 blocker 1). *StreamListener
// implements it. The routes use it to (a) fence the drain/idle guard against an
// offer in flight (EntryOccupied reads the listener's busy marks, which include
// QUEUED outstanding offers landed pre-send at offer()) and (b) read the
// execution plane's actor's CORRELATED transition result (the device drain proof
// or the named refusal) so the caller reads stopped/started or switch_not_idle
// instead of only a submission receipt.
type LifecycleResults interface {
	// EntryOccupied reports whether the entry holds any work — an accepted
	// generation OR a queued outstanding offer (the listener's mark truth).
	EntryOccupied(entry string) bool
	// AwaitResult parks for the entry's correlated lifecycle result (the
	// device transition's proof or refusal) of the demand the route just sent,
	// bounded; ok reports whether a result arrived inside the bound.
	AwaitResult(entry string, bound <-chan struct{}) (lifecycleOutcome, bool)
}

// lifecycleOutcome is the correlated lifecycle result the routes read: the
// device drain proof on success (OK), or the named refusal (Reason) — the same
// typed evidence vocabulary as the plane's `runtime_stop …` line.
type lifecycleOutcome struct {
	OK     bool
	Reason string
}

// SetLifecycleResults wires the stop/start routes' correlated-result read.
func (s *Server) SetLifecycleResults(r LifecycleResults) { s.lifecycle = r }

// RestartResults is the restart route's read of the (entry, unit)'s correlated
// restart result (the verb's drain proof or refusal).
type RestartResults interface {
	// AwaitRestartResult parks for the (entry, unit)'s correlated restart result
	// (the verb's drain proof or refusal) of the demand the route just sent,
	// bounded; ok reports whether a result arrived inside the bound.
	AwaitRestartResult(entry, unit string, bound <-chan struct{}) (wire.RestartResult, bool)
}

// restartResults returns the wired restart-result read (ok reports whether one
// is wired).
func (s *Server) restartResults() (RestartResults, bool) {
	if s.restartResultsR == nil {
		return nil, false
	}
	return s.restartResultsR, true
}

// SetRestartResults wires the restart route's correlated-result read.
func (s *Server) SetRestartResults(r RestartResults) { s.restartResultsR = r }

// decodeWakeBody accepts exactly the empty wake body `{}` (the wake demand
// carries no arguments — the target is the path). Anything else, including a
// trailing second value, is the original's named rejection shape
// (`blocked`/`wake_body_invalid`): a wake body is never silently
// ignored.
func decodeWakeBody(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // hard cap; the body is {}
	var body map[string]json.RawMessage
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil || body == nil || len(body) != 0 || dec.More() {
		writeWake(w, http.StatusBadRequest, wakeReceipt{
			State: "blocked", Code: "wake_body_invalid"})
		return false
	}
	return true
}
