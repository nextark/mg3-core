package wire

// Runtime start demand (the Device-A lifecycle route family's start verb —
// CORE_REQUESTS 2026-12-07 L307).
//
// The start route (POST /v1/runtime/device-a/start) is the control-side INGRESS of
// a relaunch demand for the named slot's entry; this event is how that demand
// crosses the one control<->execution channel (D15) to reach the entry's
// device control channel (`ctl.Start` — the registered FROZEN startup: a start
// never selects a model or profile, the row's own words).
//
// This is a DISCLOSED wire addition alongside runtime.wake (the D15 vocabulary
// is otherwise frozen) and it is deliberately NOT a grant-family record: a
// start demand mints no start authority and the execution plane's grant gate
// (INV-execution-5/6) must never see one. The EventKind value
// (EventRuntimeStart) lives with the rest of the vocabulary in dispatch.go.

// RuntimeStart is one start demand for one slot: the slot the demand names.
// The slot is an opaque data identity (INV-config-5): compared, never
// interpreted. There is deliberately NO model/profile field: the start is the
// wake seam's own relaunch (the frozen startup).
type RuntimeStart struct {
	// Slot is the slot the start demand names (opaque data). REQUIRED: an
	// empty slot is malformed at the wire boundary.
	Slot string `json:"slot"`
}

// Kind implements Event.
func (RuntimeStart) Kind() string { return EventRuntimeStart }

// Validate checks a RuntimeStart's own fields: the demand names its slot.
func (s RuntimeStart) Validate() error {
	if s.Slot == "" {
		return NewWireError("invalid_runtime_start", "slot is required", severityHigh)
	}
	return nil
}
