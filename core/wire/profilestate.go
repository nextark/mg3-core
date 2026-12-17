package wire

// Profile-state truth (the execution plane's report, INV-queue-14's readiness
// source).
//
// The control plane's named-model hold (`named_model_not_loaded`) waits for
// positively-verified loaded-profile state from the execution plane. This
// event is that report: execution tells control which registered profile is
// ACTUALLY loaded on each chain entry right now, and whether the execution
// plane itself is ready. It is state truth, never a wish: an entry whose
// backend is not positively probed ready is ABSENT from the map (there is no
// ""-loaded fiction), and a fresh report REPLACES the previous one (the
// payload is a snapshot, so it is idempotent under the stream's at-least-once
// delivery and re-attach rules — wire/stream.go).
//
// This is a DISCLOSED wire addition (the D15 vocabulary is otherwise frozen):
// without a profile-state kind the control plane cannot distinguish "no
// profile loaded" from "no execution plane", and the queue's correctness hold
// would either hold forever or release on fiction. The EventKind value
// (EventProfileState) lives with the rest of the vocabulary in dispatch.go.

// ProfileState is execution -> control state truth: the plane's readiness and
// its actually-loaded profile set. Identities are opaque data (INV-config-5):
// Profiles maps a chain-entry id (`card-GPU-…`, `remote-<name>`) to the
// registered profile identity positively verified loaded on it; compared,
// never interpreted.
type ProfileState struct {
	// Ready reports the execution plane's own readiness (config loaded and
	// its slot actors running). Zero children is ready: backends load on
	// demand.
	Ready bool `json:"ready"`
	// Profiles maps chain-entry id -> the registered profile positively
	// verified loaded there right now. An entry whose backend is not probed
	// ready is absent; an empty key or an empty profile is malformed (an
	// unloaded entry is reported by omission, never by an empty value).
	Profiles map[string]string `json:"profiles,omitempty"`
	// Unreachable lists the remote entries whose endpoint did not answer the
	// plane's last probe (CO-9): an offer there can only die at preflight
	// until a report drops the entry. A local entry is never listed (its
	// backend loads on demand). Absent = every entry answered, or a plane
	// from before the field.
	Unreachable []string `json:"unreachable,omitempty"`
}

// Kind implements Event.
func (ProfileState) Kind() string { return EventProfileState }

// Validate checks a ProfileState: entry ids and profile identities are
// non-empty opaque values when present (absent = unloaded, which is data; an
// empty string is a malformed report).
func (p ProfileState) Validate() error {
	for entry, profile := range p.Profiles {
		if entry == "" {
			return NewWireError("invalid_profile_state", "profile entry id must not be empty", severityHigh)
		}
		if profile == "" {
			return NewWireError("invalid_profile_state",
				"profile loaded on entry "+entry+" must not be empty (an unloaded entry is absent, never empty)", severityHigh)
		}
	}
	for _, entry := range p.Unreachable {
		if entry == "" {
			return NewWireError("invalid_profile_state", "unreachable entry id must not be empty", severityHigh)
		}
	}
	return nil
}
