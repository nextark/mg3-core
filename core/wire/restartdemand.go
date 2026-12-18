package wire

// Restart demand + correlated result (the config-driven resident restart).
//
// A config-driven restart of a card's resident must drain-then-restore around
// the stop, not release the interactive hold and hand the card to the next
// queued job (the defect: a config edit + a raw appctl restart cut three live
// generations and thrashed the card seven times in 25 minutes). The ruling: a
// CODE-CONTROLLED RESTART VERB — the execution plane's Manager.Restart under ONE
// host-lock acquisition, announced over this demand and answered with the
// correlated result. The demand is {entry, unit, restart_epoch} and NEVER a
// model: the verb restores the card's CONFIGURED resident (the registry's
// identity — INV-config-5), which is the same model by construction.
//
// The arbiter does NOT gate the verb (the ruling: code-controlled; it observes
// through its bounded restart record, core/control/arbiter/restart.go) and never
// releases any hold for it. The EventKind values (EventRuntimeRestart /
// EventRestartResult) live with the rest of the vocabulary in dispatch.go.
//
// These are DISCLOSED wire additions alongside the lifecycle family (the D15
// vocabulary is otherwise frozen), deliberately NOT grant-family records: a
// restart demand mints no start authority and the execution plane's grant gate
// (INV-execution-5/6) must never see one. They carry no spec mirror, the
// lifecycle family's own rule (shared/spec/ holds no runtime.* schema; the
// governing contract is docs/contracts/gateway.md).

// RuntimeRestart is one config-driven restart demand for one card's resident
// unit. The entry is the opaque config entry id the demand names (the card the
// resident runs on, INV-config-5: compared, never interpreted). The unit is the
// card's resident mg3-* unit (grammar checked at the lifecycle boundary's
// checkUnitGrammar, never here — the wire stays config-free). The epoch is the
// demand's restart epoch: an idempotency marker the stream's at-least-once
// redelivery replays harmlessly (a re-mint refreshes, never stacks). There is
// deliberately NO model field: the verb starts the same model = the card's
// configured resident.
type RuntimeRestart struct {
	// Entry is the opaque entry id (the card) the restart names. REQUIRED.
	Entry string `json:"entry"`
	// Unit is the resident unit the restart names (mg3-*.service — the
	// grammar is the lifecycle boundary's, not the wire's). REQUIRED.
	Unit string `json:"unit"`
	// Epoch is the restart epoch (idempotency marker for at-least-once
	// redelivery; echoed by the correlated result). REQUIRED positive.
	Epoch int64 `json:"epoch"`
}

// Kind implements Event.
func (RuntimeRestart) Kind() string { return EventRuntimeRestart }

// Validate checks a RuntimeRestart's own fields: the demand names its entry,
// its unit and a positive epoch.
func (r RuntimeRestart) Validate() error {
	if r.Entry == "" {
		return NewWireError("invalid_runtime_restart", "entry is required", severityHigh)
	}
	if r.Unit == "" {
		return NewWireError("invalid_runtime_restart", "unit is required", severityHigh)
	}
	if r.Epoch <= 0 {
		return NewWireError("invalid_runtime_restart", "epoch must be positive", severityHigh)
	}
	return nil
}

// RestartResult is the execution plane's CORRELATED answer of one restart
// demand (the lifecycle family's lifecycle.result shape, extended with the
// demand's epoch): the verb drains at the job boundary, restores the SAME
// model's unit and reports `restored`, or a NAMED refusal. Nothing succeeds
// silently.
type RestartResult struct {
	// Entry is the opaque entry id the demand named. REQUIRED.
	Entry string `json:"entry"`
	// Unit is the resident unit the demand named. REQUIRED.
	Unit string `json:"unit"`
	// Epoch echoes the demand's restart epoch (the idempotency marker).
	// REQUIRED positive.
	Epoch int64 `json:"epoch"`
	// OK reports the restart restored the resident (drain proven + unit active
	// again, the same model).
	OK bool `json:"ok"`
	// Reason names the refusal when OK is false: switch_not_idle (a generation
	// live past the drain bound), restart_resident_mismatch (the named unit is
	// not the card's configured resident), restart_unit_active (the unit reads
	// active with a different model loaded — a departure), restart_unit_failed
	// (the sanctioned stop or start refused). Empty on success.
	Reason string `json:"reason,omitempty"`
	// Detail carries the refusal's own words (the transition error's message).
	// Empty when the refusal names no detail.
	Detail string `json:"detail,omitempty"`
}

// Kind implements Event.
func (RestartResult) Kind() string { return EventRestartResult }

// Validate checks a RestartResult's own fields: the entry, the unit and the
// echoed epoch are named.
func (r RestartResult) Validate() error {
	if r.Entry == "" {
		return NewWireError("invalid_restart_result", "entry is required", severityHigh)
	}
	if r.Unit == "" {
		return NewWireError("invalid_restart_result", "unit is required", severityHigh)
	}
	if r.Epoch <= 0 {
		return NewWireError("invalid_restart_result", "epoch must be positive", severityHigh)
	}
	return nil
}
