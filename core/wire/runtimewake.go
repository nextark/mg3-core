package wire

// Runtime wake demand (the remote-slot wake route's transport — INV-config-8's
// `wake` seam / INV-execution-10: on-demand recovery of a remote slot's
// backend).
//
// The wake route (POST /v1/runtime/{slot}/wake) is the authenticated
// control-side INGRESS of a wake demand; this event is how that demand crosses
// the one control<->execution channel (D15) to reach the named chain entry's
// actor — the seam that re-probes the remote backend at the actor's wait
// boundary. The route answers its receipt from delivery alone (state
// "pending" — the gateway invents no readiness; readiness truth is the
// reported profile surface).
//
// This is a DISCLOSED wire addition alongside runtime.grant (the D15
// vocabulary is otherwise frozen) and it is deliberately NOT a grant-family
// record: a wake mints no start authority — the execution plane's grant gate
// (INV-execution-5/6) must never see one — and a grant is not a wake (a
// decision record never re-probes a remote backend). Reusing the grant family
// would let a recovery nudge masquerade as start authority, so the kinds stay
// separate. The EventKind value (EventRuntimeWake) lives with the rest of the
// vocabulary in dispatch.go.
//
// The Token is the presented wake credential — RUNTIME STATE (deployment
// provisioned from the runtime-state credential mechanism: the
// MG3_GATEWAY_CREDENTIAL / state-dir-file precedent, e.g. MG3_WAKE_TOKEN or
// the state-dir `wake-token` file). It is never a compiled constant, never
// committed and never printed. The control side presents it; the named entry's
// actor performs the constant-time compare against its own configured wake
// token and refuses a mismatch with its typed ErrWakeUnauthorized before the
// demand is ever published to the actor (an unauthenticated recovery request
// never reaches a backend). It rides this localhost control->execution stream
// the same way bearer credentials ride the localhost lease API.

// RuntimeWake is one wake demand for one chain entry: the entry to wake and
// the credential presented for it. Identities are opaque data (INV-config-5):
// entry is the chain-entry config id (`remote-<name>` for a remote slot) —
// compared, never interpreted; token is credential data — compared, never
// logged or echoed.
type RuntimeWake struct {
	// Entry is the chain entry to wake (opaque config id).
	Entry string `json:"entry"`
	// Token is the presented wake credential. REQUIRED: an empty string is
	// the ABSENCE of a credential, not a credential — an unauthenticatable
	// frame is malformed at the wire boundary and the control side fails
	// closed (503) before ever sending one.
	Token string `json:"token"`
}

// Kind implements Event.
func (RuntimeWake) Kind() string { return EventRuntimeWake }

// Validate checks a RuntimeWake's own fields: the demand names its target
// entry and carries a presented credential.
func (w RuntimeWake) Validate() error {
	if w.Entry == "" {
		return NewWireError("invalid_runtime_wake", "entry is required", severityHigh)
	}
	if w.Token == "" {
		return NewWireError("invalid_runtime_wake",
			"token is required (an unauthenticatable wake is never sent)", severityHigh)
	}
	return nil
}
