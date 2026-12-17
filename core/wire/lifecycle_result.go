package wire

// Lifecycle transition result (the Device-A lifecycle route family's correlated
// answer — review 2026-12-11 blocker 1, CORE_REQUESTS 2026-12-11 L307).
//
// The stop route's HTTP receipt only acknowledged SUBMISSION (`{"state":
// "stopping"}`) and the router DISCARDED the device's result body, so the
// caller could never read the transition's real outcome (the device drain proof
// or the refusal). This event is the disclosed EXECUTION->CONTROL answer of one
// lifecycle verb (runtime.stop / runtime.start): the execution plane's named
// entry's actor performs the device transition and reports its CORRELATED
// result here, so the control side (the gateway's lifecycle-result recorder,
// read by the stop/start routes) names `stopped`/`started` or the refusal
// (`switch_not_idle` when the entry was not idle, `no_control_channel` when the
// entry has no device control channel, `transition_failed` when the device
// refused).
//
// The verb is the closed {stop, start} vocabulary; the outcome is carried by
// OK plus the named Reason/Detail (the same typed-evidence idiom as the
// plane's `runtime_stop …` evidence line). This is deliberately NOT a grant-family
// record: a lifecycle verb mints no start authority and the execution plane's
// grant gate (INV-execution-5/6) must never see one. The EventKind value
// (EventLifecycleResult) lives with the rest of the vocabulary in dispatch.go.

// LifecycleResult is one lifecycle verb's correlated transition result for one
// entry: whether the transition succeeded, and if not the named refusal.
type LifecycleResult struct {
	// Verb is the lifecycle verb this answers: "stop" or "start". REQUIRED.
	Verb string `json:"verb"`
	// Entry is the opaque config entry id the transition names (the chain
	// entry the actor serves, INV-config-5: compared, never interpreted).
	// REQUIRED.
	Entry string `json:"entry"`
	// OK reports the transition succeeded (the device answered its typed
	// result; the drain proof for a stop).
	OK bool `json:"ok"`
	// Reason names the refusal in the typed evidence vocabulary when OK is
	// false: switch_not_idle / no_control_channel / transition_failed. Empty on
	// success.
	Reason string `json:"reason,omitempty"`
	// Detail carries the device's own words for the refusal (the transition
	// error's message). Empty when the refusal names no detail.
	Detail string `json:"detail,omitempty"`
}

// Kind implements Event.
func (LifecycleResult) Kind() string { return EventLifecycleResult }

// Validate checks a LifecycleResult's own fields: the verb is the closed
// {stop, start} vocabulary and the entry is named.
func (r LifecycleResult) Validate() error {
	if r.Verb != "stop" && r.Verb != "start" {
		return NewWireError("invalid_lifecycle_result", "verb must be stop or start, got "+r.Verb, severityHigh)
	}
	if r.Entry == "" {
		return NewWireError("invalid_lifecycle_result", "entry is required", severityHigh)
	}
	return nil
}
