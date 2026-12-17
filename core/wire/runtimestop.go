package wire

// Runtime stop demand (the Device-A lifecycle route family's stop verb —
// CORE_REQUESTS 2026-12-07 L307).
//
// The stop route (POST /v1/runtime/device-a/stop) is the control-side INGRESS of a
// device-side graceful stop demand for the named slot's entry; this event is
// how that demand crosses the one control<->execution channel (D15) to reach
// the entry's device control channel (`ctl.Stop`, the device pack's atomic
// transition — INV-execution-19's transaction precondition family: the gateway
// answers the drain/idle guard's receipt, the execution plane performs the
// transition and its result is the proof).
//
// This is a DISCLOSED wire addition alongside runtime.wake (the D15 vocabulary
// is otherwise frozen) and it is deliberately NOT a grant-family record: a
// stop mints no start authority and the execution plane's grant gate
// (INV-execution-5/6) must never see one. The EventKind value
// (EventRuntimeStop) lives with the rest of the vocabulary in dispatch.go.

// RuntimeStop is one stop demand for one slot: the slot the demand names. The
// slot is an opaque data identity (INV-config-5): compared, never interpreted.
type RuntimeStop struct {
	// Slot is the slot the stop demand names (opaque data). REQUIRED: an
	// empty slot is malformed at the wire boundary.
	Slot string `json:"slot"`
}

// Kind implements Event.
func (RuntimeStop) Kind() string { return EventRuntimeStop }

// Validate checks a RuntimeStop's own fields: the demand names its slot.
func (s RuntimeStop) Validate() error {
	if s.Slot == "" {
		return NewWireError("invalid_runtime_stop", "slot is required", severityHigh)
	}
	return nil
}
