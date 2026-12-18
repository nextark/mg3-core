package slot

import (
	"errors"
	"fmt"

	"github.com/nextark/mg3-core/core/wire"
)

// Refusal classification and the run-failure code vocabulary (INV-
// execution-15). Hostram.go sibling pattern (core/execution/lifecycle):
// a closed typed vocabulary with doc-commented codes, one typed struct and
// small coercion helpers — unknown codes fail closed to a safe typed
// fallback, never free text and never a guessed member.
//
// INV-execution-15: a decoded backend failure carries exactly one closed
// refusal class — `hard` (a deterministic capacity/context refusal: the
// backend measured prompt+reservation >= the model's context contract and
// refused; re-measuring cannot admit the generation), `transient` (a
// backend-readiness or otherwise non-deterministic failure: it retries only
// under the queue's existing bounded backoff, INV-queue-8 — never a new
// backoff and never a terminal refusal at admission), or `pending` (a
// readiness observation that could not be completed: it is NOT a refusal at
// all — the offer holds briefly and re-observes, INV-execution-16). A hard
// capacity refusal terminalizes IMMEDIATELY as the typed
// `context_length_exceeded` job.error with its fixed public message and ZERO
// retries, uniformly for every request kind (no kind branch exists anywhere
// in this classification). Owner: core/execution/slot (the vocabulary and
// the run-failure mapping); the classification itself is decided where the
// backend error is decoded (core/execution/lifecycle/refusalclass.go).

// RefusalClass is the closed hard|transient|pending classification of one
// decoded backend failure or readiness observation.
type RefusalClass string

const (
	// ClassHard: a deterministic refusal (measured capacity overflow).
	// Terminalizes immediately, zero retries — for every request kind.
	ClassHard RefusalClass = "hard"
	// ClassTransient: a non-deterministic failure (backend readiness,
	// transport, protocol). It retries only under the existing bounded
	// backoff (INV-queue-8); it is never terminalized as a hard refusal.
	ClassTransient RefusalClass = "transient"
	// ClassPending: a readiness observation that could not be completed.
	// It is never a refusal: no ack, no admission, no failure record.
	ClassPending RefusalClass = "pending"
)

// ClassifyRefusalCode maps a typed code to its closed class. An unknown code
// fails closed to ClassTransient (the safe typed fallback): an unmeasured
// failure is never minted as deterministic, and it stays on the bounded
// transient path whose budget terminalizes it in the worst case.
func ClassifyRefusalCode(code string) RefusalClass {
	switch code {
	case wire.CodeContextLength:
		return ClassHard
	case CodeObservationPending:
		return ClassPending
	default:
		return ClassTransient
	}
}

// The closed run-failure / refusal code vocabulary. A change to this set is a
// contract change (docs/contracts/execution.md INV-execution-15/16).
const (
	// RunFailedCode is the job.error code of a failed run (INV-execution-5):
	// the run reported an error or produced no usable retained result. It is
	// the generic typed fallback for any failure without a more precise
	// closed code, and the code the boundary's Failing seam receives; the
	// adapter builds the wire.Err (job.error event) with it and the queue
	// records the error terminal — an error is not a result status
	// (core/wire: errors ride job.error). The spelling is the wire's
	// (wire.CodeRunFailed): the queue's entry breaker counts it (INV-queue-25).
	RunFailedCode = wire.CodeRunFailed
	// LaunchBudgetExceededCode is the typed code of a launch-budget expiry:
	// the backend was launched by this grant and
	// was not ready by the readiness ceiling. Distinct from the mid-run death
	// (RunFailedCode): the queue re-queues it under a bounded per-job retry.
	LaunchBudgetExceededCode = wire.CodeLaunchBudgetExceeded
	// The hard capacity/context refusal's code is the wire's
	// (wire.CodeContextLength, INV-execution-15): this package owns its
	// semantics and its fixed public message (PublicMessage), not its spelling.
	// So is a result that is not an answer (wire.CodeResultInvalid, the
	// INV-execution-5 answer rule — ParseCompletion): until 2026-11-14 it was
	// missing from NewRunError's closed set and the boundary's named
	// `result_invalid` silently fell back to `run_failed`.
	// CodeObservationPending is the typed code of a PENDING readiness
	// observation (INV-execution-16). It is NEVER a job.error code and never
	// a refusal record: it names the hold/log evidence of an observation
	// that could not be completed.
	CodeObservationPending = "observation_pending"
)

// PublicMessage is the fixed public message of a typed code: the sanitized
// boundary copy (the message equivalent callers show), never upstream free
// text and never the backend's own body. An empty answer means the code
// carries its own caller-named message (the generic run_failed shape).
func PublicMessage(code string) string {
	if code == wire.CodeContextLength {
		return "The request exceeds the model context window. Compact the conversation and retry."
	}
	return ""
}

// RunError is one typed decoded run failure (the classification the backend
// error decode produces and the run boundary consumes). It is data: Class is
// the closed refusal class, Code the closed failure code and Msg the named
// gap (a fixed public message for typed public codes; a caller-named message
// otherwise — never upstream free text on a hard code).
type RunError struct {
	Class RefusalClass
	Code  string
	Msg   string
	// IncidentID is the execution owner's interruption identity (the queue-fixes
	// design note): the arbiter stop-grant ID of the in-flight stop that
	// killed this run, when the run's failure WAS that stop (the lifecycle's
	// racing-completion path — beginCompletionID). ADDITIVE and opaque:
	// compared, never interpreted (INV-config-5); empty for every other
	// failure (a genuine mid-run death, a transport EOF, an unknown fault —
	// "retain per-attempt counting when cause is unknown"). It rides the
	// boundary's job.error as wire.Err.IncidentID; never sniffed from the
	// message, never a new code (INV-execution-15).
	IncidentID string
}

// Error implements error.
func (e *RunError) Error() string { return e.Code + ": " + e.Msg }

// WithIncident returns a copy of the failure carrying the incident identity
// (the execution owner's interruption ID — the lifecycle's stop-grant path).
// It is the additive seam the racing-completion run_failed uses: the closed
// vocabulary's constructors keep their signatures, and only the one path that
// KNOWS the stop grant's ID attributes it. An empty id is the valid
// unknown-cause shape and changes nothing.
func (e *RunError) WithIncident(id string) *RunError {
	if e == nil || id == "" {
		return e
	}
	out := *e
	out.IncidentID = id
	return &out
}

// RunErrorf builds a typed run failure carrying an incident identity
// (the queue-fixes design note): NewRunError's closed coercion plus the
// additive IncidentID. The id is opaque data (INV-config-5): the caller names
// the interruption (the arbiter stop-grant ID), never a minted counter and
// never message text. An empty id reads the unknown-cause shape unchanged.
func RunErrorf(class RefusalClass, code, msg, incidentID string) *RunError {
	return NewRunError(class, code, msg).WithIncident(incidentID)
}

// NewRunError builds a typed run failure. Unknown class/code values fail
// closed to the safe typed fallbacks (ClassTransient / RunFailedCode) — a
// typed vocabulary never carries a free-text code.
func NewRunError(class RefusalClass, code, msg string) *RunError {
	switch class {
	case ClassHard, ClassTransient, ClassPending:
	default:
		class = ClassTransient
	}
	switch code {
	case RunFailedCode, wire.CodeContextLength, CodeObservationPending, wire.CodeResultInvalid, wire.CodeLaunchBudgetExceeded:
	default:
		code = RunFailedCode
	}
	return &RunError{Class: class, Code: code, Msg: msg}
}

// RunErrorOf reports the typed failure behind err: a *RunError passes through
// unchanged; any other error is the safe typed fallback (ClassTransient /
// RunFailedCode carrying the error's message); nil reports nil. The actor's
// run boundary records exactly what this returns — the classification is
// decided where the backend error is decoded, never re-guessed here.
func RunErrorOf(err error) *RunError {
	if err == nil {
		return nil
	}
	var typed *RunError
	if errors.As(err, &typed) {
		return typed
	}
	return NewRunError(ClassTransient, RunFailedCode, err.Error())
}

// The closed phase names of a RefusalNotice log line.
const (
	// PhaseRun names the run boundary (the typed run failure).
	PhaseRun = "run"
	// PhaseObservationHold names the pending-observation hold (INV-execution-16).
	PhaseObservationHold = "observation_hold"
)

// RefusalNotice is the typed log evidence of one classified failure or
// pending observation (INV-execution-15/16: distinguishing evidence in logs,
// `refusal_class=hard|transient|pending`, so future incidents are one grep).
// It is emitted at the observation through the actor's RefusalLog sink — the
// durable job.error is separate and rides the boundary.
type RefusalNotice struct {
	JobID string
	Class RefusalClass
	Code  string
	Phase string
}

// Line renders the structured, greppable log line:
// `refusal_class=hard code=context_length_exceeded job=<id> phase=run`.
// The class and code are the typed vocabulary's canonical values (an unknown
// class renders its safe fallback), so the line never carries free text.
func (n RefusalNotice) Line() string {
	class := n.Class
	switch class {
	case ClassHard, ClassTransient, ClassPending:
	default:
		class = ClassTransient
	}
	return fmt.Sprintf("refusal_class=%s code=%s job=%s phase=%s", class, n.Code, n.JobID, n.Phase)
}
