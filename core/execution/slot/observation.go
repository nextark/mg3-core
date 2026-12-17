package slot

import "context"

// Typed readiness observation (INV-execution-16).
//
// INV-execution-16: a readiness observation is typed, not a bare bool. A
// PENDING observation — one that could not be COMPLETED (the readiness
// metadata is momentarily unobservable) — is neither readiness nor a refusal:
// the offer HOLDS briefly (the configured observation hold) and re-observes
// at a later tick. It is never recorded as a refusal — no offer ack, no
// admission, no failure record — and it never consumes a retry budget. An
// observed NOT-READY stays the ordinary transient answer (busy; the queue
// re-offers under its existing bounded backoff, INV-queue-8). Owner:
// core/execution/slot (the vocabulary and the actor's hold); the
// observation classification is decided at the probe (core/execution/
// lifecycle/refusalclass.go).

// ReadinessState is the closed typed readiness observation.
type ReadinessState int

const (
	// ReadinessReady: a positive, verified readiness probe (INV-execution-5/9
	// — never "started", never a stale cached observation).
	ReadinessReady ReadinessState = iota
	// ReadinessNotReady: the probe OBSERVED the backend not ready (loading,
	// unverified, or positively absent). Transient: answered busy and
	// re-offered under INV-queue-8's bounded backoff.
	ReadinessNotReady
	// ReadinessPending: the observation could not be completed (momentarily
	// unobservable). Not a refusal and not an eligibility verdict: the offer
	// holds briefly and re-observes (INV-execution-16).
	ReadinessPending
)

// String renders the canonical vocabulary value.
func (s ReadinessState) String() string {
	switch s {
	case ReadinessReady:
		return "ready"
	case ReadinessPending:
		return "pending"
	default:
		return "not_ready"
	}
}

// ReadinessObserver is an optional ExecutionClient capability: the typed
// readiness observation (INV-execution-16). A client without the capability
// is observed through its Readiness bool (true -> ready, false -> not-ready;
// a legacy client cannot report a pending observation). The PidSource
// capability is the same seam pattern (INV-execution-1).
type ReadinessObserver interface {
	// ObserveReadiness reports the typed observation of the backend RIGHT
	// NOW. It never starts anything beyond what Readiness already does and
	// never admits: ReadinessPending means the observation itself could not
	// complete, never "the backend is down".
	ObserveReadiness(ctx context.Context) ReadinessState
}
