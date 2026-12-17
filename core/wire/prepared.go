package wire

import (
	"encoding/json"
	"fmt"
	"math"
)

// Prepared-reply surface shapes (docs/contracts/gateway.md "Prepared-reply
// surface"). This file is the ONE Go owner of the five prepared request bodies
// and the typed state row the surface answers; the gateway's prepared handlers
// decode the requests strictly (DisallowUnknownFields) and project the queue's
// prepared decisions onto the row (the lease surface's layering: the wire owns
// the FORM, the queue owns the state).
//
// Semantics (ported from the old worker's prepared-reply surface,
// backend/runtime_plane/core/workers/_prepared_jobs_context.py — the read-only
// the original — and pinned by converse/turn/prepared's typed rows):
//
//   - prepare: durably reserve a NON-RUNNABLE reply job under a caller-stable
//     job id (empty id = the durable side mints one). A successful reserve
//     answers `prepared`; a repeat of a live reservation renews it (the payload
//     is replaced — the old worker's reuse path); a job the durable side
//     already released answers its current state with `already_released` and is
//     never re-minted; a terminal row answers the typed terminal receipt
//     (`already_released` + `terminal`).
//   - replace_prepared: durably replace the non-runnable payload. A landed
//     replacement answers `prepared` + `replaced: true`; a released job answers
//     its current state with `replaced: false, already_released: true` (a
//     replacement NEVER re-runs a released job); a non-prepared row is the
//     named rejection `job is not prepared (status=<current>)`.
//   - release_prepared: cross the runnable boundary exactly once (prepared ->
//     queued). The one real release answers `queued`; a repeat answers the
//     current state with `already_released` + `current_status` (a second
//     release is a no-op receipt, never a re-run); a terminal row answers the
//     typed terminal receipt; a missing row is the named rejection.
//   - abandon_prepared: drop only an unreleased reservation into a marked
//     terminal error (`prepared_abandoned:<reason>` — never a silent delete).
//     The real abandon answers `abandoned` + `reason`; a repeat answers
//     `already_abandoned: true`; a released job answers
//     `abandoned: false, already_released: true`; anything else is the named
//     rejection.
//   - wait: the bounded wait on one job id until it reaches a terminal state
//     (done | error | cancelled). It answers the terminal state row (the old
//     `/job` poll row's branch-on vocabulary) or the NAMED timeout outcome
//     `timeout waiting for job <id>` (the old run_job_timeout_payload shape).
//     It never hangs unbounded: the request's `timeout_secs` is clamped to
//     [0, PreparedWaitMaxTimeoutSecs] and an absent value takes the named
//     default.
//
// Closed-shape discipline (the AcquireRequest precedent): every request body
// carries exactly the key set its type governs and nothing else (the gateway
// decodes with DisallowUnknownFields), and the state row is a closed struct —
// the emitted key set is a subset of the governed set below, per outcome. The
// durable row vocabulary (`already_released` / `replaced` / `already_abandoned`
// / `prepared_abandoned:<reason>`) is kept byte-faithful because callers
// branch on it.

// Prepared row statuses (the durable-side vocabulary every caller branches on;
// the job lifecycle states of docs/contracts/queue.md INV-queue-2 plus the
// abandon receipt's `abandoned` and the present-but-absent `not_found` read).
const (
	PreparedStatusPrepared  = "prepared"
	PreparedStatusQueued    = "queued"
	PreparedStatusRunning   = "running"
	PreparedStatusDone      = "done"
	PreparedStatusError     = "error"
	PreparedStatusCancelled = "cancelled"
	PreparedStatusAbandoned = "abandoned"
	PreparedStatusNotFound  = "not_found"
)

// Prepared wait bounds. The old client's knobs are the contract here:
// `max_wait_secs` default 300s is both the default and the maximum the server
// will wait (a larger request is clamped — never an unbounded hang), and a
// negative or non-finite timeout is a named request-shape rejection, never a
// silent repair.
const (
	PreparedWaitDefaultTimeoutSecs = 300.0
	PreparedWaitMaxTimeoutSecs     = 300.0
)

// PreparedReasonMaxChars is the durable side's reason bound (the old surface
// truncated every abandon reason at 180 chars before recording it).
const PreparedReasonMaxChars = 180

// Prepared job-id grammar (shared/spec/job.json's JobId: `^[A-Za-z0-9]
// [A-Za-z0-9._-]{0,127}$` — a conservative charset superset of every scoped
// id). Hand-rolled, never a regexp (the shape is fixed and small; the
// codebase pattern is identity.go's isUID / lease.go's validLeaseID).
func ValidPreparedJobID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// PreparedPrepare is the prepare body — exactly `payload` + `job_id` (the old
// call shape: `{"payload": {...}}`, with `job_id` present only when the caller
// owns a stable event-scoped identity; an absent/empty id lets the durable
// side mint one).
type PreparedPrepare struct {
	Payload json.RawMessage `json:"payload"`
	JobID   string          `json:"job_id,omitempty"`
}

// PreparedReplace is the replace body — exactly `job_id` + `payload`.
type PreparedReplace struct {
	JobID   string          `json:"job_id"`
	Payload json.RawMessage `json:"payload"`
}

// PreparedRelease is the release body — exactly `job_id`.
type PreparedRelease struct {
	JobID string `json:"job_id"`
}

// PreparedAbandon is the abandon body — exactly `job_id` + `reason` (reason
// optional; an absent/empty reason takes the durable side's own default).
type PreparedAbandon struct {
	JobID  string `json:"job_id"`
	Reason string `json:"reason,omitempty"`
}

// PreparedWait is the bounded wait body — exactly `job_id` + `timeout_secs`
// (timeout optional; see PreparedWaitDefaultTimeoutSecs).
type PreparedWait struct {
	JobID       string   `json:"job_id"`
	TimeoutSecs *float64 `json:"timeout_secs,omitempty"`
}

// Validate checks the prepare body: the payload must be a JSON object (the
// preserved worker payload) and the caller-stable id, when present, must be in
// the JobId grammar.
func (r PreparedPrepare) Validate() error {
	if err := validatePreparedPayload(r.Payload); err != nil {
		return err
	}
	if r.JobID != "" && !ValidPreparedJobID(r.JobID) {
		return NewWireError("invalid_prepared_job_id",
			"prepared job_id must match the JobId grammar ("+
				"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$)", severityHigh)
	}
	return nil
}

// Validate checks the replace body: a required job id in the JobId grammar and
// a JSON-object payload.
func (r PreparedReplace) Validate() error {
	if err := validatePreparedJobID(r.JobID); err != nil {
		return err
	}
	return validatePreparedPayload(r.Payload)
}

// Validate checks the release body: exactly the job id.
func (r PreparedRelease) Validate() error {
	return validatePreparedJobID(r.JobID)
}

// Validate checks the abandon body: the job id; the reason is free text the
// durable side truncates at PreparedReasonMaxChars (the old contract).
func (r PreparedAbandon) Validate() error {
	return validatePreparedJobID(r.JobID)
}

// Validate checks the wait body: the job id and, when present, a finite
// non-negative timeout that is bounded above by PreparedWaitMaxTimeoutSecs
// (the server clamps a larger request; a negative or non-finite value is a
// named rejection, never a repair).
func (r PreparedWait) Validate() error {
	if err := validatePreparedJobID(r.JobID); err != nil {
		return err
	}
	if r.TimeoutSecs != nil {
		t := *r.TimeoutSecs
		if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 {
			return NewWireError("invalid_prepared_timeout",
				"prepared wait timeout_secs must be a finite, non-negative number", severityHigh)
		}
	}
	return nil
}

// WaitTimeout returns the bounded wait budget in seconds: the request's value
// clamped to [0, PreparedWaitMaxTimeoutSecs], or the named default.
func (r PreparedWait) WaitTimeout() float64 {
	if r.TimeoutSecs == nil {
		return PreparedWaitDefaultTimeoutSecs
	}
	t := *r.TimeoutSecs
	if t > PreparedWaitMaxTimeoutSecs {
		return PreparedWaitMaxTimeoutSecs
	}
	return t
}

func validatePreparedJobID(id string) error {
	if !ValidPreparedJobID(id) {
		return NewWireError("invalid_prepared_job_id",
			"prepared job_id must match the JobId grammar ("+
				"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$)", severityHigh)
	}
	return nil
}

// validatePreparedPayload requires a JSON object payload (the preserved worker
// payload). A missing, null, scalar or array payload is a named rejection.
func validatePreparedPayload(raw json.RawMessage) error {
	if len(raw) == 0 {
		return NewWireError("invalid_prepared_payload",
			"prepared payload is required and must be a JSON object", severityHigh)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return NewWireError("invalid_prepared_payload",
			"prepared payload is required and must be a JSON object", severityHigh)
	}
	return nil
}

// PreparedQueueInfo is the closed queue-metadata node of the prepared rows
// that carry one (the wait rows and the wait timeout row — the old
// run_job_timeout_payload family). position is the 1-based rank among queued
// jobs (0 = the job is not in the queued order); depth is the queued count;
// avg_job_secs is the store-backed observed average (0 = none observed). The
// old ETA learner's `poll_after_secs` / `eta_*` hints have no mg3 source yet —
// they are absent by omission, never invented.
type PreparedQueueInfo struct {
	Position   int     `json:"position"`
	Depth      int     `json:"depth"`
	AvgJobSecs float64 `json:"avg_job_secs"`
}

// PreparedState is the closed prepared-slot state row — the answer shape of
// every prepared verb (the old durable-side rows, kept byte-faithful where
// callers branch). Required keys: `status`, `job_id`. Every other key is
// optional and emitted only by the outcomes that carry it (the per-outcome
// key sets are pinned by tests/contracts/wire and docs/contracts/gateway.md):
//
//	prepare reserved    status job_id priority
//	prepare renewed     status job_id priority renewed
//	prepare released    status job_id priority already_released
//	prepare terminal    status job_id already_released terminal
//	replace landed      status job_id replaced
//	replace refused     status job_id replaced already_released
//	release landed      status job_id priority queue_position queue_depth
//	release repeat      status job_id priority queue_position queue_depth
//	                    already_released current_status
//	release terminal    status job_id already_released terminal
//	abandon landed      status job_id reason already_abandoned
//	abandon repeat      status job_id reason already_abandoned
//	abandon refused     status job_id abandoned already_released
//	not prepared        status job_id message
//	wait terminal       status job_id priority queue_position queue_depth
//	                    queued_ts started_ts finished_ts result|error
//	                    cancelled queue
//	wait timeout        status job_id message error timeout_secs queue
//	durable failure     status job_id code message
//
// `status` is one of the PreparedStatus* vocabulary; a rejection row answers
// `status: "error"` with the named `message`.
type PreparedState struct {
	Status           string             `json:"status"`
	JobID            string             `json:"job_id"`
	Priority         int                `json:"priority,omitempty"`
	Message          string             `json:"message,omitempty"`
	Error            string             `json:"error,omitempty"`
	Reason           string             `json:"reason,omitempty"`
	CurrentStatus    string             `json:"current_status,omitempty"`
	Code             string             `json:"code,omitempty"`
	Result           json.RawMessage    `json:"result,omitempty"`
	QueuePosition    *int               `json:"queue_position,omitempty"`
	QueueDepth       *int               `json:"queue_depth,omitempty"`
	QueuedTS         *float64           `json:"queued_ts,omitempty"`
	StartedTS        *float64           `json:"started_ts,omitempty"`
	FinishedTS       *float64           `json:"finished_ts,omitempty"`
	Replaced         *bool              `json:"replaced,omitempty"`
	Renewed          *bool              `json:"renewed,omitempty"`
	Abandoned        *bool              `json:"abandoned,omitempty"`
	AlreadyReleased  *bool              `json:"already_released,omitempty"`
	AlreadyAbandoned *bool              `json:"already_abandoned,omitempty"`
	Terminal         *bool              `json:"terminal,omitempty"`
	Cancelled        *bool              `json:"cancelled,omitempty"`
	TimeoutSecs      *float64           `json:"timeout_secs,omitempty"`
	Queue            *PreparedQueueInfo `json:"queue,omitempty"`
}

// PreparedNotPreparedMessage builds the named rejection message the old
// durable side answered for a slot that is not prepared (`current` is the
// durable status, or "unknown" when no row exists).
func PreparedNotPreparedMessage(current string) string {
	if current == "" {
		current = "unknown"
	}
	return fmt.Sprintf("job is not prepared (status=%s)", current)
}

// PreparedTimeoutMessage builds the named wait-timeout outcome message (the
// old run_job_timeout_payload shape: `timeout waiting for job <id>`).
func PreparedTimeoutMessage(jobID string) string {
	return "timeout waiting for job " + jobID
}
