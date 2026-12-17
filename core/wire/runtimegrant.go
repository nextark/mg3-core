package wire

import "math"

// Runtime decision transport (the arbiter's decision record, D15).
//
// start/stop/flip of an entry's resident runtime are the ARBITER's decisions
// (INV-arbiter-4/5, INV-execution-5): "the arbiter ... is the only component
// that may stop or start a resident model". Until now no D15 event carried
// those decisions, so an on-demand load started the entry's resident runtime
// with no proven grant and a host-RAM-excluded resident refused
// (host_ram_busy) "until a grant can reach the start transaction". This event
// is that grant: the decision record the arbiter mints at its grant/release
// decisions and the execution plane's start transactions consume (the
// execution side's grant gate — INV-execution-6).
//
// The grant is the arbiter's decision record and NOTHING else mints one:
// recording demand is never a grant (the demand-only entry point's rule,
// INV-arbiter-11/12) and a lease body never carries one (the wire lease API
// answers a decision; this event IS the decision).
//
// This is a DISCLOSED wire addition (the D15 vocabulary is otherwise frozen):
// without a decision kind the execution plane cannot distinguish "the arbiter
// decided this start" from "something claimed it", and the host-RAM exclusion
// gate could never close (INV-execution-6). The EventKind value
// (EventRuntimeGrant) lives with the rest of the vocabulary in dispatch.go.

// Runtime decision kinds (closed set): what the arbiter decided the entry's
// runtime may do.
const (
	// RuntimeDecisionStart: the grant admits starting Runtime on Entry.
	RuntimeDecisionStart = "start"
	// RuntimeDecisionStop: the arbiter decided Entry's Runtime must stop (the
	// lease-ending release's decision — the release-side restore of
	// INV-arbiter-5 rides it). It carries no start authority.
	RuntimeDecisionStop = "stop"
	// RuntimeDecisionSwitch: the flip decision — the grant admits starting
	// Runtime on Entry AND stopping the runtimes named in StoppedUnits. It is
	// ONE grant family (stop A, start B is one decision record).
	RuntimeDecisionSwitch = "switch"
)

// RuntimeGrant is the arbiter's runtime decision record: it names the chain
// entry and the runtime the decision governs, the decision kind, and — for a
// start/switch — the grant identity (the lease id the arbiter decided on), the
// job it admits and the grant's expiry. Identities are opaque data
// (INV-config-5): entry is the chain-entry config id, runtime is the
// registered model key of the entry's resident runtime — compared, never
// interpreted.
//
// A start/switch grant is consumed EXACTLY once by the matching runtime start
// (the execution plane's grant gate) and is worthless past its expiry: the
// gate matches entry + runtime + grant identity, refuses a wrong-identity or
// expired record by name, and never guesses (INV-execution-6).
type RuntimeGrant struct {
	// Entry is the chain entry the decision governs (opaque config id).
	Entry string `json:"entry"`
	// Runtime is the runtime/model key the decision names (the registered
	// model key of the entry's resident runtime — the identity the arbiter
	// decided on).
	Runtime string `json:"runtime"`
	// Decision is the decision kind: start | stop | switch (closed set).
	Decision string `json:"decision"`
	// GrantID is the grant identity (the lease id the arbiter decided on).
	// Required on start/switch; on stop it names the lease whose end drives
	// the stop.
	GrantID string `json:"grant_id,omitempty"`
	// JobID is the job the grant admits ("" = no job grant).
	JobID string `json:"job_id,omitempty"`
	// ExpiresAt is the grant's expiry in fractional Unix seconds (the lease
	// expiry the arbiter recorded). Required (> 0) on start/switch — an
	// unexpired check needs an expiry — and 0 on a stop (no grant window).
	ExpiresAt float64 `json:"expires_at,omitempty"`
	// StoppedUnits lists the runtimes the decision stops (switch: the flip's
	// stopped unit(s); empty on start/stop).
	StoppedUnits []string `json:"stopped_units,omitempty"`
	// HostRAMBytes is the host RAM the arbiter admitted a host-RAM-excluded
	// start against (INV-arbiter-13): the runtime's declared need plus the
	// growth the ledger reserved for every other holder, in bytes. 0 = no
	// ledger figure (a start the ledger did not admit by fit). The execution
	// plane copies it onto the unit's start ticket.
	HostRAMBytes int64 `json:"host_ram_bytes,omitempty"`
}

// Kind implements Event.
func (RuntimeGrant) Kind() string { return EventRuntimeGrant }

// Validate checks a RuntimeGrant's own fields: the entry and runtime
// identities are present, the decision kind is in the closed set, and the
// grant identity + expiry are present exactly where they carry authority
// (start/switch). A start grant without an identity or expiry is malformed —
// "unexpired" is only decidable against an expiry, and a grant nobody can
// identify is authority nobody can hold. StoppedUnits name what a switch stops
// and are empty on the other kinds (a start that stops something IS a switch).
func (g RuntimeGrant) Validate() error {
	if g.Entry == "" {
		return NewWireError("invalid_runtime_grant", "entry is required", severityHigh)
	}
	if g.Runtime == "" {
		return NewWireError("invalid_runtime_grant", "runtime is required", severityHigh)
	}
	if g.StoppedUnits != nil {
		for _, u := range g.StoppedUnits {
			if u == "" {
				return NewWireError("invalid_runtime_grant", "stopped_units must name runtimes, never empty", severityHigh)
			}
		}
	}
	if g.HostRAMBytes < 0 || (g.HostRAMBytes > 0 && g.Decision == RuntimeDecisionStop) {
		return NewWireError("invalid_runtime_grant", "host_ram_bytes is a non-negative start/switch figure", severityHigh)
	}
	if math.IsNaN(g.ExpiresAt) || math.IsInf(g.ExpiresAt, 0) || g.ExpiresAt < 0 {
		return NewWireError("invalid_runtime_grant", "expires_at must be finite and non-negative", severityHigh)
	}
	switch g.Decision {
	case RuntimeDecisionStart, RuntimeDecisionSwitch:
		if g.GrantID == "" {
			return NewWireError("invalid_runtime_grant",
				g.Decision+" decision must carry its grant identity (grant_id)", severityHigh)
		}
		if g.ExpiresAt <= 0 {
			return NewWireError("invalid_runtime_grant",
				g.Decision+" decision must carry its grant expiry (expires_at > 0): an unexpired check needs an expiry", severityHigh)
		}
		if g.Decision == RuntimeDecisionSwitch && len(g.StoppedUnits) == 0 {
			return NewWireError("invalid_runtime_grant",
				"switch decision must name the runtime(s) it stops (stop A, start B is one decision record)", severityHigh)
		}
		if g.Decision == RuntimeDecisionStart && len(g.StoppedUnits) > 0 {
			return NewWireError("invalid_runtime_grant",
				"start decision stops nothing (a start that stops a runtime is a switch)", severityHigh)
		}
	case RuntimeDecisionStop:
		if len(g.StoppedUnits) > 0 {
			return NewWireError("invalid_runtime_grant",
				"stop decision names its own runtime (stopped_units belong to a switch)", severityHigh)
		}
	default:
		return NewWireError("invalid_runtime_grant",
			"decision must be start|stop|switch, got "+g.Decision, severityHigh)
	}
	return nil
}
