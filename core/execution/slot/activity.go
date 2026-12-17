package slot

import (
	"fmt"
	"time"
)

// The real-work activity clock's observation vocabulary (INV-execution-17).
//
// INV-execution-17: the idle/activity clock that feeds the INV-execution-12
// idle-grace decision (core/execution/lifecycle's ProfilePolicy.IdleReturn
// / Switch) is refreshed ONLY by real backend execution — an admitted
// generation committed to the backend transport, its own end, and the two
// cooperative aborts (INV-execution-3's client cancel and INV-execution-14's
// wall-clock expiry, D1: the abort is the run's LAST real-execution moment and
// the idle/warm grace anchors there). A dispatch that dies at preflight or
// refusal — offered but never committed to a generation — NEVER refreshes it:
// phantom traffic cannot masquerade as activity and starve a model switch (the
// mg3 phantom-clock incident). Every observation is typed here and
// renders one greppable evidence line
// (`idle_clock_refresh=real|phantom-ignored job=… phase=…`) at the clock
// consumer (core/execution/lifecycle's idle runtime). Owner:
// core/execution/slot (this vocabulary — the emitting actor);
// core/execution/lifecycle (the clock that consumes it).

// ActivityKind is the closed classification of one activity observation. The
// values ARE the evidence vocabulary: the clock's refresh line renders them
// verbatim.
type ActivityKind string

const (
	// ActivityReal: actual backend execution (a generation that started on
	// the model, its own end, or a cooperative abort of one). The only kind
	// that refreshes the activity clock (INV-execution-17).
	ActivityReal ActivityKind = "real"
	// ActivityPhantom: a dispatch that died at preflight or refusal and is
	// deliberately NOT activity (INV-execution-17). The clock is never
	// touched; the observation is logged so starve attempts are one grep.
	ActivityPhantom ActivityKind = "phantom-ignored"
)

// The closed phase names of an ActivityNotice (where the observation
// happened). A change to this set is a contract change (INV-execution-17).
const (
	// PhaseActivityRun: the generation committed to the backend transport
	// (the run's execution commit — the dispatch died nowhere).
	PhaseActivityRun = "run"
	// PhaseActivityComplete: the generation's own end (its result arrived
	// without a cooperative abort — the run finished on the model).
	PhaseActivityComplete = "complete"
	// PhaseActivityCancelAbort: the cooperative cancel's transport abort
	// (D1: the grace anchors at the cancellation moment).
	PhaseActivityCancelAbort = "cancel_abort"
	// PhaseActivityDeadline: the wall-clock expiry's transport abort (D1's
	// same-abort-semantics clause).
	PhaseActivityDeadline = "deadline_abort"
	// PhaseActivityPreflight: the dispatch died before the generation
	// committed (a readiness/observation/lease preflight death).
	PhaseActivityPreflight = "preflight"
	// PhaseActivityRefusal: the dispatch was refused (entry targeting, an
	// unresolvable persona binding, an undeclared chain-entry runtime).
	PhaseActivityRefusal = "refusal"
	// The dispatch was answered busy. Each busy branch names itself, so the
	// queue's refused offers can be counted per cause (FINISH_PLAN CO-9).
	//
	// PhaseActivityBusyRunning: the slot was running or quiescing another job.
	PhaseActivityBusyRunning = "busy_running"
	// PhaseActivityBusyUnservable: the job's runtime is outside what the
	// entry's client serves.
	PhaseActivityBusyUnservable = "busy_unservable"
	// PhaseActivityBusyIdentity: the entry's observed served identity (a
	// profiled remote slot's loaded profile) is not the one the job states
	// (INV-execution-8's served-identity clause, servedidentity.go).
	PhaseActivityBusyIdentity = "busy_identity"
	// PhaseActivityBusyPark: weaker work for another runtime while the parked
	// hold protects the loaded one.
	PhaseActivityBusyPark = "busy_park"
	// PhaseActivityBusyGrace: equal-priority, session-less work for another
	// runtime inside the park's idle grace.
	PhaseActivityBusyGrace = "busy_grace"
	// PhaseActivityBusyLeaseTurn: the parked lease could not be ended so the
	// offered runtime's own lease could be acquired.
	PhaseActivityBusyLeaseTurn = "busy_lease_turn"
	// PhaseActivitySwitch: a verified INV-execution-19 switch receipt (the
	// idempotent already-loaded no-op included — the identity was positively
	// verified). The grace re-anchors here so a freshly loaded profile is not
	// immediately idle-returned. Emitted by the remote switch wiring
	// (core/execution/lifecycle/switchwire.go; PLAN §2.4's activity set).
	PhaseActivitySwitch = "switch"
	// PhaseActivityIdentity: the positively-observed loaded identity CHANGED
	// after the wiring's first observation (a different profile name, or an
	// identity appearing/disappearing through positive observation): the
	// backend was physically replaced. The first observation only
	// synchronizes, and an unobservable moment never changes the tracker's
	// identity — a flapping probe can therefore never masquerade as activity
	// (INV-execution-17's phantom-immunity discipline).
	PhaseActivityIdentity = "identity"
	// PhaseActivityRecovery: a finished-owner terminal recovery relaunched the
	// exact frozen profile (INV-execution-10) — real backend execution.
	PhaseActivityRecovery = "recovery"
)

// ActivityNotice is one typed activity observation (INV-execution-17). The
// actor emits exactly one per dispatched offer that reached a generation
// commit (ActivityReal) or died before one (ActivityPhantom), and one per
// real-execution end (its own completion or a cooperative abort). At is the
// actor's injected-clock observation moment carried VERBATIM to the clock: the
// grace anchor is the observation instant, never the clock consumer's own
// later read (D1: "the grace anchors at the cancellation moment" and "never
// reset the idle/warm grace" after it).
type ActivityNotice struct {
	// JobID is the dispatched job the observation belongs to.
	JobID string
	// Kind is the closed real|phantom-ignored classification.
	Kind ActivityKind
	// Phase is the closed phase the observation happened in.
	Phase string
	// At is the observation moment on the actor's injected clock.
	At time.Time
}

// Line renders the structured, greppable evidence line:
// `idle_clock_refresh=real job=jobA phase=run`. The kind renders its canonical
// value (an unknown kind renders the safe phantom fallback — an unclassifiable
// observation is never counted as activity).
func (n ActivityNotice) Line() string {
	kind := n.Kind
	switch kind {
	case ActivityReal, ActivityPhantom:
	default:
		kind = ActivityPhantom
	}
	return fmt.Sprintf("idle_clock_refresh=%s job=%s phase=%s", kind, n.JobID, n.Phase)
}
