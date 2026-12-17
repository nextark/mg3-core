package slot

import "fmt"

// The cooperative-abort evidence vocabulary (D1/D2).
//
// Two typed evidence logs, one per named event, each with its phase info (the
// reliability bar: every failure one-grep diagnosable):
//
//   - `cancel_abort_accepted job=<id> phase=<phase>` — a cooperatively
//     CANCELLED job's own socket abort accepted as its quiescence resolution
//     when the positive idle proof could not be obtained (D2,
//     INV-execution-4's cancel-abort acceptance; the mg3
//     cancel_abort_accepted pattern). It claims no observed abort and never
//     authorises a stop.
//   - `deadline_abort job=<id> phase=<phase>` — the job wall-clock expiry
//     aborting the in-flight generation request at the backend transport
//     boundary (D1's same-abort-semantics clause on INV-execution-14).
//
// Owner: core/execution/slot (this vocabulary and the emitting actor).

// AbortKind is the closed cooperative-abort evidence kind. A change to this
// set is a contract change (D1/D2).
type AbortKind string

const (
	// AbortCancelAccepted: the cooperative cancel's socket abort accepted as
	// the job's quiescence resolution (D2). Emitted exactly once per job, at
	// the acceptance — never when the positive idle proof resolved it.
	AbortCancelAccepted AbortKind = "cancel_abort_accepted"
	// AbortDeadline: the wall-clock expiry aborted the generation request
	// (INV-execution-14's abort clause). Emitted exactly once per run, at
	// the FIRST observed expiry (the DeadlineNotice records the same
	// observation with its measurement).
	AbortDeadline AbortKind = "deadline_abort"
)

// AbortNotice is the typed log evidence of one cooperative-abort event. It is
// emitted through the actor's AbortLog sink — the durable job outcome (the
// typed cancelled/deadline terminal) is separate and rides the job boundary.
type AbortNotice struct {
	// JobID is the job the abort or acceptance belongs to.
	JobID string
	// Kind is the closed cancel_abort_accepted | deadline_abort kind.
	Kind AbortKind
	// Phase is the closed phase the event happened in (run for the deadline
	// abort; quiescing for the quiescence acceptance).
	Phase string
}

// Line renders the structured, greppable evidence line:
// `cancel_abort_accepted job=jobA phase=quiescing`. The kind renders its
// canonical value (an unknown kind renders the conservative deadline
// fallback, never a free-text code).
func (n AbortNotice) Line() string {
	kind := n.Kind
	switch kind {
	case AbortCancelAccepted, AbortDeadline:
	default:
		kind = AbortDeadline
	}
	return fmt.Sprintf("%s job=%s phase=%s", kind, n.JobID, n.Phase)
}
