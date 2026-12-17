package wire

// Slot-state report (the L311 disclosed wire addition — CORE_REQUESTS
// 2026-12-09 L311).
//
// The slot actor's phase state JSON (INV-execution-1's state machine: idle /
// acquiring / running / quiescing) was the execution plane's own log line
// alone: control never consumed it, so a slot that went idle WITHOUT sending
// a terminal for its running job left the queue's running row a zombie (the
// 2026-12-09 incident class). This event is the disclosed exposure of the
// phase snapshot across the one control<->execution channel (D15): the
// plane sends the phase at the actor's emit cadence (state-change driven,
// never per tick) and the control's slot-idle sink terminalizes zombie rows
// on an idle report with no running job.
//
// The phase vocabulary is the SLOT's own (slot.Phase values): control compares
// against the two names it cares about (`idle` and `running`) and never
// interprets the rest. The EventKind value (EventSlotState) lives with the
// rest of the vocabulary in dispatch.go. The disclosure idiom is ProfileState's
// (a state-truth snapshot that REPLACES the previous one per entry).

// SlotState is one entry's phase report: the entry, the phase, the running job
// id when the phase carries one, the report's moment, and (since review
// 2026-12-11 blocker 2) the departed attempt's identity with a monotonically
// ordered revision and the reporting execution process's epoch.
//
// The three additive fields are the attempt-scoped reconcile's evidence
// (CORE_REQUESTS 2026-12-11 L322): an idle report alone carries NO departing job
// identity and NO freshness, so control used the entry-only empty snapshot as
// permission to terminalize the WHOLE current mark set — including a job a later
// accept had just started. Revision orders the reports (a stale/duplicate report
// never re-reconciles), Epoch separates execution incarnations (a report of a
// dead process never reconciles the live one), and DepartedJobID names the
// attempt that actually ended (the reconcile terminalizes ONLY that attempt's
// still-running row). All three are ADDITIVE: a consumer reading only the legacy
// fields still reads the phase exactly; a control from before the addition reads
// zero values (the reconcile then falls back to the entry-only snapshot — the
// legacy behavior, never worse).
type SlotState struct {
	// Entry is the opaque config entry id the report names (the chain entry
	// the actor serves, INV-queue-15 — a local card or a remote slot,
	// INV-config-5: compared, never interpreted). REQUIRED.
	Entry string `json:"entry"`
	// Phase is the slot's own phase name (idle/acquiring/running/quiescing).
	// REQUIRED: an empty phase is malformed at the wire boundary.
	Phase string `json:"phase"`
	// JobID is the running job id when Phase is running; ABSENT on an idle
	// report — the absence IS the data (the same omission idiom as
	// ProfileState's absent entries).
	JobID string `json:"job_id,omitempty"`
	// At is the report's moment (the actor's injected clock, float seconds).
	At float64 `json:"at"`
	// Revision is the actor's monotonically ordered state revision (incremented
	// on every emit). It is the freshness guard: control keeps the entry's last
	// seen revision and ignores a report whose revision does not advance (a
	// stale or duplicate delivery never re-reconciles). Zero on an actor from
	// before the addition (the reconcile then treats every report as fresh — the
	// legacy behavior).
	Revision uint64 `json:"revision,omitempty"`
	// Epoch is the reporting execution process's identity (its incarnation). It
	// is the old-incarnation guard: a report whose epoch differs from the
	// current peer's names another process and never reconciles the live one.
	// Empty on an actor from before the addition (no epoch guard — legacy).
	Epoch string `json:"epoch,omitempty"`
	// DepartedJobID is the attempt that JUST ended (the job id the actor was
	// running at the last running->idle transition). It is the departed-attempt
	// identity the reconcile terminalizes: an idle report names the ONE attempt
	// whose row it releases, so a later accept's row is never touched. ABSENT on
	// a pure idle report with no departure (the reconcile is then a no-op — never
	// entry-empty permission to terminalize the current set).
	DepartedJobID string `json:"departed_job_id,omitempty"`
}

// Kind implements Event.
func (SlotState) Kind() string { return EventSlotState }

// Validate checks a SlotState's own fields: entry + phase non-empty, job id
// optional (an idle report has none).
func (s SlotState) Validate() error {
	if s.Entry == "" {
		return NewWireError("invalid_slot_state", "entry is required", severityHigh)
	}
	if s.Phase == "" {
		return NewWireError("invalid_slot_state", "phase is required", severityHigh)
	}
	return nil
}
