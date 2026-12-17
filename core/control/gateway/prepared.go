package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Prepared-reply surface (docs/contracts/gateway.md "Prepared-reply surface").
//
// Five declared POST routes serve the prepared-reply wire the old stack's
// worker surface owned (`/prepared/{prepare,replace,release,abandon}` + the
// bounded `wait`): Rhea's prepared replies and the review transport's
// round-trip (prepare -> wait -> replace -> release -> terminal) run over this
// surface through the one gateway (INV-gateway-1).
//
// Layering (the lease surface's precedent): the QUEUE owns the prepared state
// (core/control/queue/prepared.go — prepared/replaced/released/abandoned,
// INV-queue-2); this file validates the wire (the closed bodies in
// core/wire/prepared.go, decoded with DisallowUnknownFields) and projects
// the queue's typed decisions onto the closed state rows. The wire vocabulary
// (`already_released` / `replaced` / `already_abandoned` /
// `prepared_abandoned:<reason>`) is kept byte-faithful because callers branch
// on it.
//
// Answers: every prepared STATE outcome rides its typed row at HTTP 200 (the
// row vocabulary IS the contract's answer shape — a rejection like
// `job is not prepared (status=...)` is a state answer the caller branches on,
// never a transport failure). HTTP 4xx is reserved for request faults (a body
// that does not match its closed schema, an id outside the JobId grammar, a
// negative wait timeout). Admission refusals of `prepare` (unknown persona,
// out-of-range declared priority, a full queue) answer the stable admission
// envelope, mirroring the chat path.
//
// Ids (operator ruling 2026-10-28 — no auth, no scope checks): any loopback
// caller may address any prepared id. `prepare` is the one verb allowed to
// MINT: an id bound to no durable row may be reserved by the caller, and an
// existing row is adopted or renewed (INV-queue-1) — never re-minted.

// preparedVerb names one prepared route for the row projection (typed: control
// flow switches on the enum, never a raw literal).
type preparedVerb string

const (
	preparedVerbPrepare preparedVerb = "prepare"
	preparedVerbReplace preparedVerb = "replace"
	preparedVerbRelease preparedVerb = "release"
	preparedVerbAbandon preparedVerb = "abandon"
	preparedVerbWait    preparedVerb = "wait"
)

// The bounded wait's pacing (the old client's knobs): a poll sleeps at most
// preparedWaitMaxPollSecs even when slower, never faster than
// preparedWaitMinPollSecs, and defaults to preparedWaitPollSecs.
const (
	preparedWaitPollSecs    = 1.0
	preparedWaitMinPollSecs = 0.5
	preparedWaitMaxPollSecs = 5.0
)

// The durable-failure row's fixed copy per verb (the old worker's messages;
// never raw error text — the typed `code` is the precise rejection).
var preparedDurableFailureMessage = map[preparedVerb]string{
	preparedVerbPrepare: "job payload/state could not be persisted; nothing was prepared",
	preparedVerbReplace: "prepared payload/state replacement was not durable",
	preparedVerbRelease: "prepared job could not be durably released",
	preparedVerbAbandon: "prepared job could not be durably abandoned",
	preparedVerbWait:    "prepared job state could not be read",
}

// handlePreparedPrepare serves POST /v1/prepared/prepare: durably reserve a
// non-runnable reply job under the caller's stable id (or mint one).
func (s *Server) handlePreparedPrepare(w http.ResponseWriter, r *http.Request) {
	var body wire.PreparedPrepare
	if !s.decodePreparedBody(w, r, &body) {
		return
	}
	if err := body.Validate(); err != nil {
		writePreparedWireError(w, err)
		return
	}
	facts, ok := s.preparedFacts(w, body.Payload)
	if !ok {
		return
	}
	// The persona-scoped LoRA policy (lora.go) shapes the prepared payload
	// too: a released prepared job runs exactly like a direct admission.
	shaped, lerr := s.shapePersonaLora(body.Payload, facts.Persona)
	if lerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_payload", lerr.Error())
		return
	}
	shaped, rerr := s.shapeReasoning(shaped, facts.Persona)
	if rerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", rerr.code, rerr.msg)
		return
	}
	res := s.queue.Prepare(queue.PrepareInput{
		JobID:   body.JobID,
		Payload: shaped,
		Facts:   facts,
	})
	s.writePrepared(w, preparedVerbPrepare, res)
}

// handlePreparedReplace serves POST /v1/prepared/replace: durably replace one
// non-runnable payload (a replacement never re-runs a released job).
func (s *Server) handlePreparedReplace(w http.ResponseWriter, r *http.Request) {
	var body wire.PreparedReplace
	if !s.decodePreparedBody(w, r, &body) {
		return
	}
	if err := body.Validate(); err != nil {
		writePreparedWireError(w, err)
		return
	}
	facts, ok := s.preparedFacts(w, body.Payload)
	if !ok {
		return
	}
	// The persona-scoped LoRA policy (lora.go): a replacement payload is
	// shaped exactly like the original prepare.
	shaped, lerr := s.shapePersonaLora(body.Payload, facts.Persona)
	if lerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_payload", lerr.Error())
		return
	}
	shaped, rerr := s.shapeReasoning(shaped, facts.Persona)
	if rerr != nil {
		writeError(w, http.StatusBadRequest, "bad_request", rerr.code, rerr.msg)
		return
	}
	res := s.queue.ReplacePrepared(body.JobID, shaped, facts)
	s.writePrepared(w, preparedVerbReplace, res)
}

// handlePreparedRelease serves POST /v1/prepared/release: publish the prepared
// slot to queued exactly once (a repeat is a no-op receipt).
func (s *Server) handlePreparedRelease(w http.ResponseWriter, r *http.Request) {
	var body wire.PreparedRelease
	if !s.decodePreparedBody(w, r, &body) {
		return
	}
	if err := body.Validate(); err != nil {
		writePreparedWireError(w, err)
		return
	}
	s.writePrepared(w, preparedVerbRelease, s.queue.ReleasePrepared(body.JobID))
}

// handlePreparedAbandon serves POST /v1/prepared/abandon: drop only an
// unreleased reservation into its marked terminal error.
func (s *Server) handlePreparedAbandon(w http.ResponseWriter, r *http.Request) {
	var body wire.PreparedAbandon
	if !s.decodePreparedBody(w, r, &body) {
		return
	}
	if err := body.Validate(); err != nil {
		writePreparedWireError(w, err)
		return
	}
	s.writePrepared(w, preparedVerbAbandon, s.queue.AbandonPrepared(body.JobID, body.Reason))
}

// handlePreparedWait serves POST /v1/prepared/wait: the bounded wait on one
// job id until it reaches a terminal state (done | error | cancelled). It
// answers the terminal state row or the NAMED timeout outcome
// (`timeout waiting for job <id>`, the old run_job_timeout_payload shape) —
// never an unbounded hang (the request budget is clamped at the wire).
func (s *Server) handlePreparedWait(w http.ResponseWriter, r *http.Request) {
	var body wire.PreparedWait
	if !s.decodePreparedBody(w, r, &body) {
		return
	}
	if err := body.Validate(); err != nil {
		writePreparedWireError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.waitPrepared(body.JobID, body.WaitTimeout()))
}

// waitPrepared runs the bounded wait loop: one state read per pass over the
// queue's durable row (the old client's poll cadence, clamped), answering the
// terminal row, the present-but-absent `not_found` read, or the named timeout
// row with the LAST queue projection carried verbatim.
func (s *Server) waitPrepared(jobID string, timeoutSecs float64) wire.PreparedState {
	deadline := time.Now().Add(time.Duration(timeoutSecs * float64(time.Second)))
	for {
		j, err := s.queue.Get(jobID)
		switch {
		case errors.Is(err, queue.ErrNotFound):
			// present-but-absent: an adopt-first client may admit (the
			// job-status read's same vocabulary).
			return wire.PreparedState{Status: wire.PreparedStatusNotFound, JobID: jobID}
		case err != nil:
			return wire.PreparedState{Status: wire.PreparedStatusError, JobID: jobID,
				Code:    "durable_persistence_failed",
				Message: preparedDurableFailureMessage[preparedVerbWait]}
		}
		if row, terminal := s.terminalWaitRow(jobID, *j); terminal {
			return row
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return s.preparedTimeoutRow(jobID, timeoutSecs)
		}
		sleep := preparedWaitPollSecs
		if sleep < preparedWaitMinPollSecs {
			sleep = preparedWaitMinPollSecs
		}
		if sleep > preparedWaitMaxPollSecs {
			sleep = preparedWaitMaxPollSecs
		}
		if time.Duration(sleep*float64(time.Second)) > remaining {
			sleep = remaining.Seconds()
		}
		time.Sleep(time.Duration(sleep * float64(time.Second)))
	}
}

// terminalWaitRow projects one terminal durable row onto the wait answer (the
// old `/job` poll row's branch-on vocabulary). terminal is false for a
// non-terminal row.
func (s *Server) terminalWaitRow(jobID string, j queue.Job) (wire.PreparedState, bool) {
	switch j.Status {
	case queue.StatusDone, queue.StatusError, queue.StatusCancelled:
	default:
		return wire.PreparedState{}, false
	}
	row := wire.PreparedState{
		Status:   string(j.Status),
		JobID:    jobID,
		Priority: j.Priority,
	}
	s.fillQueueNode(&row, jobID)
	row.QueuedTS = optionalTS(j.QueuedAt)
	row.StartedTS = optionalTS(j.StartedAt)
	row.FinishedTS = optionalTS(j.FinishedAt)
	switch j.Status {
	case queue.StatusDone:
		row.Result = j.Result
	case queue.StatusError:
		msg := j.Error
		if msg == "" {
			msg = "job failed"
		}
		row.Error = msg
	case queue.StatusCancelled:
		row.Cancelled = boolPtr(true)
	}
	return row, true
}

// preparedTimeoutRow builds the named wait-timeout outcome (the old
// run_job_timeout_payload shape): `timeout waiting for job <id>`, the bounded
// budget that ran out, and the LAST queue projection carried verbatim.
func (s *Server) preparedTimeoutRow(jobID string, timeoutSecs float64) wire.PreparedState {
	msg := wire.PreparedTimeoutMessage(jobID)
	row := wire.PreparedState{
		Status:      wire.PreparedStatusError,
		JobID:       jobID,
		Message:     msg,
		Error:       msg,
		TimeoutSecs: floatPtr(timeoutSecs),
	}
	s.fillQueueNode(&row, jobID)
	return row
}

// fillQueueContext fills the row's queue-position/depth context from the
// queue's own projections (never re-derived metadata).
func (s *Server) fillQueueContext(row *wire.PreparedState, jobID string) {
	position, depth := s.queuePosition(jobID)
	row.QueuePosition = position
	row.QueueDepth = intPtr(depth)
}

// fillQueueNode additionally fills the row's closed queue node (the wait rows
// and the wait timeout row — the old run_job_timeout_payload family).
func (s *Server) fillQueueNode(row *wire.PreparedState, jobID string) {
	s.fillQueueContext(row, jobID)
	avg, _ := s.queue.ObservedAverageJobSeconds()
	pos := 0
	if row.QueuePosition != nil {
		pos = *row.QueuePosition
	}
	row.Queue = &wire.PreparedQueueInfo{Position: pos, Depth: *row.QueueDepth, AvgJobSecs: avg}
}

// queuePosition returns the job's 1-based rank among queued rows (nil when the
// job is not in the queued order) and the queued depth.
func (s *Server) queuePosition(jobID string) (*int, int) {
	depth := 0
	var position *int
	for _, j := range s.queue.Ordered() {
		if j.Status != queue.StatusQueued {
			continue
		}
		depth++
		if j.JobID == jobID {
			position = intPtr(depth)
		}
	}
	return position, depth
}

// writePrepared projects one prepared decision onto its closed row (or the
// stable admission envelope for an admission refusal).
func (s *Server) writePrepared(w http.ResponseWriter, verb preparedVerb, res queue.PreparedResult) {
	if res.Kind == queue.PreparedRefused {
		writeAdmissionError(w, queue.AdmitResult{Error: res.Err, Retryable: res.Retryable})
		return
	}
	writeJSON(w, http.StatusOK, s.preparedRow(verb, res))
}

// preparedRow is the ONE projection from a typed prepared decision to the
// closed wire row (core/wire/prepared.go documents each outcome's exact
// key set; the old durable rows are kept byte-faithful where callers branch).
func (s *Server) preparedRow(verb preparedVerb, res queue.PreparedResult) wire.PreparedState {
	jobID := ""
	status := wire.PreparedStatusError
	priority := 0
	if res.Job != nil {
		jobID = res.Job.JobID
		status = string(res.Job.Status)
		priority = res.Job.Priority
	}
	row := wire.PreparedState{Status: status, JobID: jobID}
	switch res.Kind {
	case queue.PreparedReserved:
		row.Status = wire.PreparedStatusPrepared
		row.Priority = priority
	case queue.PreparedRenewed:
		row.Status = wire.PreparedStatusPrepared
		row.Priority = priority
		row.Renewed = boolPtr(true)
	case queue.PreparedReplaced:
		row.Status = wire.PreparedStatusPrepared
		row.Replaced = boolPtr(true)
	case queue.PreparedReleased:
		row.Status = wire.PreparedStatusQueued
		row.Priority = priority
		s.fillQueueContext(&row, jobID)
	case queue.PreparedAlreadyReleased:
		row.AlreadyReleased = boolPtr(true)
		switch verb {
		case preparedVerbReplace:
			row.Replaced = boolPtr(false)
		case preparedVerbAbandon:
			row.Abandoned = boolPtr(false)
		case preparedVerbRelease:
			row.Priority = priority
			s.fillQueueContext(&row, jobID)
			row.CurrentStatus = status
		case preparedVerbPrepare:
			row.Priority = priority
		}
	case queue.PreparedTerminal:
		row.AlreadyReleased = boolPtr(true)
		row.Terminal = boolPtr(true)
	case queue.PreparedAlreadyAbandoned:
		row.Status = wire.PreparedStatusAbandoned
		row.Reason = res.Reason
		row.AlreadyAbandoned = boolPtr(true)
	case queue.PreparedAbandoned:
		row.Status = wire.PreparedStatusAbandoned
		row.Reason = res.Reason
		row.AlreadyAbandoned = boolPtr(false)
	case queue.PreparedNotPrepared:
		row.Status = wire.PreparedStatusError
		current := ""
		if res.Job != nil {
			current = string(res.Job.Status)
		}
		row.Message = wire.PreparedNotPreparedMessage(current)
	case queue.PreparedDurableFailure:
		row.Status = wire.PreparedStatusError
		row.Code = "durable_persistence_failed"
		row.Message = preparedDurableFailureMessage[verb]
	}
	return row
}

// decodePreparedBody strictly decodes one closed prepared request body within
// the request-body bound. A body carrying a key its shape does not govern, a
// non-object body, or a trailing second value is the named request-shape
// rejection `invalid_prepared_request` (the lease decode's precedent).
func (s *Server) decodePreparedBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, ok := readPreparedBody(w, r)
	if !ok {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_prepared_request",
			"prepared body does not match its schema: "+err.Error())
		return false
	}
	if dec.More() {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_prepared_request",
			"prepared body must be a single JSON object")
		return false
	}
	return true
}

// readPreparedBody reads the request body within maxRequestBodyBytes
// (untrusted wire boundary: a body past the bound is rejected by the reader,
// never buffered whole). The payload IS a chat payload, so an over-bound body
// is the chat surface's typed 413 `request_body_too_large`.
func readPreparedBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w)
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_prepared_request",
			"prepared request body is unreadable")
		return nil, false
	}
	return raw, true
}

// writePreparedWireError writes one wire validation refusal as the named 400.
func writePreparedWireError(w http.ResponseWriter, err error) {
	var werr *wire.WireError
	code := "invalid_prepared_request"
	if errors.As(err, &werr) && werr.Code != "" {
		code = wire.UpstreamSanitize(werr.Code)
	}
	writeError(w, http.StatusBadRequest, "bad_request", code, err.Error())
}

// preparedFacts derives the prepared row's admitted facts from the preserved
// payload (the old worker derived them from the job dict at every payload
// install). The SELECTOR rule mirrors the chat contract (operator ruling
// 2026-10-28): the payload's `persona` overrides its `model`, and the selector
// must resolve to a registered persona — unknown or absent is 400 with the
// valid persona names in the message. The declared priority proposal is
// `priority`, else the legacy `queue_priority` (the shared two-key lookup),
// honored as-is (0-5: declared 0 is the operator's P0 root lane, admitted only
// from a root-lane persona — the queue's named refusal governs); absent -> the
// persona's `priority.default` rules (INV-queue-3 amended). A present-but-
// non-integer value is a named request-shape rejection, never a silent zero.
func (s *Server) preparedFacts(w http.ResponseWriter, payload json.RawMessage) (queue.PreparedFacts, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_prepared_payload",
			"prepared payload is required and must be a JSON object")
		return queue.PreparedFacts{}, false
	}
	persona, ok := s.resolvePersonaSelector(w, stringField(obj, "persona"), stringField(obj, "model"))
	if !ok {
		return queue.PreparedFacts{}, false
	}
	priority, ok := declaredPriority(w, obj)
	if !ok {
		return queue.PreparedFacts{}, false
	}
	return queue.PreparedFacts{
		Persona:    persona,
		SessionID:  stringField(obj, "session_id"),
		JobClass:   stringField(obj, "job_class"),
		NamedModel: stringField(obj, "named_model"),
		Priority:   priority,
	}, true
}

// --- small projection helpers ---------------------------------------------

func boolPtr(b bool) *bool        { return &b }
func intPtr(n int) *int           { return &n }
func floatPtr(f float64) *float64 { return &f }

// optionalTS renders a durable timestamp when present (a zero column is NULL).
func optionalTS(ts float64) *float64 {
	if ts == 0 {
		return nil
	}
	return floatPtr(ts)
}
