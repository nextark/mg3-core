package wire

import (
	"encoding/json"
	"math"
	"strings"
)

// Named-profile demand publication (the queue's demand feed and the operator's
// explicit selection — INV-queue-17).
//
// A remote slot's entry actor owns its profile switch decision (only the
// actor's own idle waiter may select its profile; INV-execution-19). That
// decision needs one input the actor cannot derive itself: WHICH registered
// profile the queue's waiting work actually demands. Until now no wire event
// carried named-model demand across the control<->execution channel, so an
// idle remote entry could only sit on its anchor profile while named-model
// jobs waited in the INV-queue-14 correctness hold (`named_model_not_loaded`)
// for a profile nobody would load. This event is that demand feed: the queue
// publisher's named-model hold demand per (entry, profile) — and its release —
// plus the operator's explicit selection, all in ONE shape.
//
// This is a DISCLOSED wire addition (the D15 vocabulary is otherwise frozen;
// runtime.grant / runtime.wake precedent): without a demand kind the execution
// plane cannot distinguish "the queue's work wants this profile" from "the
// backend happened to serve it", and the switch policy could never run. The
// EventKind value (EventProfileDemand) lives with the rest of the vocabulary
// in dispatch.go.
//
// It is deliberately wake-class and demand-ONLY: a demand row mints NO
// authority (the execution plane's grant gate — INV-execution-5/6 — must never
// see one), it is never a lease and carries no grant identity or expiry, and
// it performs no routing or hold change (the named entry's actor consumes it;
// dispatch still requires the INV-queue-14 hold to clear on the EXACT reported
// profile). Demand is data — the INV-execution-6 demand-ledger discipline
// ("unknown or unproven demand is not authority") in its wire form. The
// demand_only marker is const true on every instance: a frame that claims
// anything else is malformed, and the strict decode below rejects any
// authority-shaped extra key outright.
//
// Identities are opaque data (INV-config-5): entry is the chain-entry config
// id (`remote-<name>` for a remote slot) and profile is the registered
// named_model identity — compared, never interpreted.

// Profile-demand sources (closed set): who demanded the profile.
const (
	// ProfileDemandSourceQueue is the INV-queue-17 publisher's named-model
	// hold demand (a waiting job's `named_model_not_loaded` demand,
	// INV-queue-14).
	ProfileDemandSourceQueue = "queue-demand"
	// ProfileDemandSourceOperator is the operator's explicit selection (the
	// named-profiles-for-explicit-selection precedent): the same demand data,
	// the same authority discipline.
	ProfileDemandSourceOperator = "operator-selection"
)

// ProfileDemand is one named-profile demand row — or its release. Identities
// are opaque data (INV-config-5): Entry is the chain-entry config id the
// demand targets (routed only to that entry's actor), Profile is the demanded
// registered named_model identity. Profile is nullable BY CONTRACT: the key is
// present on every instance, and an explicit null is the RELEASE of the demand
// named by DemandID (the row's life is the job's wait — no demand history
// survives a job leaving the queue). Priority is the demand's admitted
// priority band (INV-queue-3's 1-5, carried unchanged per INV-queue-4): the
// queue publishes its demand in that order, and the field is present on
// queue-demand rows and absent on operator-selection rows.
//
// DemandID is the row's identity (the event id): minted once per standing
// (source, entry, profile) demand and carried unchanged by that demand's
// release, so a release names exactly what it ends and a redelivery is
// idempotent under the stream's at-least-once delivery. At is the freshness
// anchor (fractional Unix seconds): a consumer keeps the freshest row per
// (source, entry, profile) and treats an older redelivery as idempotent.
type ProfileDemand struct {
	// DemandID is the demand row's identity (opaque; the release's handle).
	DemandID string `json:"demand_id"`
	// Entry is the chain entry the demand targets (opaque config id).
	Entry string `json:"entry"`
	// Profile is the demanded named_model identity (opaque registered
	// model/profile name), or nil for the release of the demand named by
	// DemandID. A demand row names a non-empty identity; "" is malformed.
	Profile *string `json:"profile"`
	// Source is who demanded it: queue-demand | operator-selection (closed set).
	Source string `json:"source"`
	// DemandOnly is the wake-class marker: const true — demand data, never
	// authority.
	DemandOnly bool `json:"demand_only"`
	// At is the demand row's emission time in fractional Unix seconds
	// (freshness metadata; must be finite and positive).
	At float64 `json:"at"`
	// Priority is the demand's admitted priority band (1-5, INV-queue-3),
	// present on queue-demand rows and absent on operator-selection rows
	// (0 = not provided; the row carries no fabricated priority).
	Priority int `json:"priority,omitempty"`
	// Class is the demand's chat/coding class (2026-10-29 final-wire
	// decision, item 4): derived from the demanding job's PERSONA CAPABILITY
	// (llm.coding vs llm.chat — the operator's law: the caller's model name
	// IS the persona), never the HTTP route. A NAMED-MODEL hold demand is
	// switch demand REGARDLESS of class; the class governs unnamed chat
	// demand only (the original rule 3 — chat never forces a switch). Present on
	// queue-demand rows ("chat" | "coding"), absent elsewhere.
	Class string `json:"class,omitempty"`
	// Unit / JobID / LiveOwnerProof / Eligible are the COLD-GATE evidence
	// (the fallback-demand half, INV-execution-10 — 2026-10-29 final-wire
	// decision, item 1): the queue's proven demand row behind this demand
	// (queue/demand.go's DemandRow — "resident unit + job id + live owner
	// proof"; Eligible marks it eligible fallback demand). They are the
	// demand's own PROOF fields (demand data with its proof — still never a
	// grant identity or expiry: a proof of the demand's holder is not a
	// lease grant, and the gate still adjudicates "unknown or unproven
	// demand is not authority"). Present on proven queue-demand rows.
	Unit           string `json:"unit,omitempty"`
	JobID          string `json:"job_id,omitempty"`
	LiveOwnerProof string `json:"live_owner_proof,omitempty"`
	Eligible       bool   `json:"eligible,omitempty"`
	// LocalCardLeases is the COLD-GATE evidence (the lease-id busy-proof
	// half, INV-execution-10 — 2026-10-29 final-wire decision, item 2): the
	// arbiter's lease state projected per registered LOCAL card (card entry
	// id -> the live lease id holding it; absent/"" = not proven busy). It
	// is EVIDENCE (a cold start requires all local cards proven busy), never
	// authority for the demand — the gate's Proven discipline applies to the
	// demand row above, and a proof naming an unregistered card is unknown.
	LocalCardLeases map[string]string `json:"local_card_leases,omitempty"`
	// Preempt is the queue's verdict that this demand outweighs the loaded
	// profile's queued work (docs/QUEUE_PLAN.md A.2-11): the demanding job's
	// aged band on the entry is strictly stronger than the strongest aged
	// band of the loaded runtime's queued work there, or the job is foreign
	// and due there (its band's wait window is out). False when the loaded
	// runtime has no queued work (demand_preemption_seconds and the idle
	// grace decide). Data, never authority: the entry's actor still switches
	// only between jobs (INV-execution-18/19).
	Preempt bool `json:"preempt,omitempty"`
}

// Profile-demand classes (closed set, 2026-10-29 final-wire decision item 4):
// the demand's chat/coding class, derived from the demanding job's persona
// capability (llm.coding vs llm.chat — never the HTTP route).
const (
	ProfileDemandClassChat   = "chat"
	ProfileDemandClassCoding = "coding"
)

// Kind implements Event.
func (ProfileDemand) Kind() string { return EventProfileDemand }

// profileDemandKeys is the closed body key set. "kind" is the frame envelope's
// discriminator (dispatch.go): DecodeEvent hands the whole tagged frame down,
// so the strict decode tolerates exactly that one non-body key and nothing
// else. Every unknown key — an authority-shaped extra such as a grant identity
// or expiry — is rejected, never silently dropped: this event is demand data
// and has no authority field to carry one.
var profileDemandKeys = map[string]bool{
	"kind": true, "demand_id": true, "entry": true, "profile": true,
	"source": true, "demand_only": true, "at": true, "priority": true,
	// 2026-10-29 final-wire disclosed additions (the cold-gate evidence +
	// the demand's class; see the struct docs): DECLARED keys, still demand
	// data — the frame carries no grant identity and no expiry.
	"class": true, "unit": true, "job_id": true, "live_owner_proof": true,
	"eligible": true, "local_card_leases": true,
	// docs/QUEUE_PLAN.md A.2-11: the queue's band-window verdict.
	"preempt": true,
}

// profileDemandRequired is the key set present on every instance. profile is
// in the list because its KEY is required and its VALUE is nullable (the
// explicit-null release) — the "required (and nullable when null is shown)"
// discipline.
var profileDemandRequired = []string{"demand_id", "entry", "profile", "source", "demand_only", "at"}

// UnmarshalJSON strictly decodes a ProfileDemand body: unknown keys are
// rejected (never dropped), every required key must be PRESENT (profile may be
// present-as-null, never absent), and the decoded fields then pass Validate —
// the Lease unmarshal discipline (json.go), applied so an authority-shaped or
// malformed demand frame fails at the wire boundary instead of degrading into
// a plausible-looking row.
func (d *ProfileDemand) UnmarshalJSON(data []byte) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return NewWireError("invalid_profile_demand",
			"profile.demand must be a JSON object: "+err.Error(), severityHigh)
	}
	for k := range obj {
		if !profileDemandKeys[k] {
			return NewWireError("invalid_profile_demand",
				"unknown field "+k+": a profile.demand row is demand data and carries no undeclared or authority-shaped key", severityHigh)
		}
	}
	for _, req := range profileDemandRequired {
		if _, ok := obj[req]; !ok {
			return NewWireError("invalid_profile_demand",
				req+" is required (profile is nullable — a release carries an explicit null — but never absent)", severityHigh)
		}
	}
	type alias ProfileDemand // methods dropped: default decode, no recursion
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return NewWireError("invalid_profile_demand", err.Error(), severityHigh)
	}
	*d = ProfileDemand(a)
	return d.Validate()
}

// Validate checks a ProfileDemand's own fields: the row names its demand
// identity and target entry, the profile is either a non-empty opaque identity
// or the explicit-null release (never an empty name), the source is in the
// closed set, the wake-class marker is honestly const true (demand data, never
// authority), the freshness anchor is finite and positive (an "unexpired" or
// "fresher" read is only decidable against a real clock value), and a provided
// priority is in the admitted 1-5 band.
func (d ProfileDemand) Validate() error {
	if d.DemandID == "" {
		return NewWireError("invalid_profile_demand", "demand_id is required", severityHigh)
	}
	if d.Entry == "" {
		return NewWireError("invalid_profile_demand", "entry is required", severityHigh)
	}
	if d.Profile != nil && *d.Profile == "" {
		return NewWireError("invalid_profile_demand",
			"profile must name a registered identity or be the explicit null release (an empty string is neither)", severityHigh)
	}
	switch d.Source {
	case ProfileDemandSourceQueue, ProfileDemandSourceOperator:
	default:
		return NewWireError("invalid_profile_demand",
			"source must be "+ProfileDemandSourceQueue+" or "+ProfileDemandSourceOperator+", got "+d.Source, severityHigh)
	}
	if !d.DemandOnly {
		return NewWireError("invalid_profile_demand",
			"demand_only must be true: a profile.demand row is demand data and mints no authority", severityHigh)
	}
	if math.IsNaN(d.At) || math.IsInf(d.At, 0) || d.At <= 0 {
		return NewWireError("invalid_profile_demand",
			"at must be a finite positive clock value (freshness is only decidable against one)", severityHigh)
	}
	if d.Priority != 0 && (d.Priority < 1 || d.Priority > 5) {
		return NewWireError("invalid_profile_demand",
			"priority must be in 1-5 when provided (INV-queue-3)", severityHigh)
	}
	// 2026-10-29 final-wire disclosed fields: the class is the closed
	// chat/coding set when present; the cold-gate evidence fields are opaque
	// identities (INV-config-5 — compared, never interpreted) and are
	// non-empty when present; the lease map names non-empty card ids. The
	// PROVEN discipline (resident unit + job id + live owner proof +
	// eligibility) stays the consumer's adjudication ("unknown or unproven
	// demand is not authority") — this boundary only rejects malformed rows.
	if d.Class != "" && d.Class != ProfileDemandClassChat && d.Class != ProfileDemandClassCoding {
		return NewWireError("invalid_profile_demand",
			"class must be "+ProfileDemandClassChat+" or "+ProfileDemandClassCoding+" when provided, got "+d.Class, severityHigh)
	}
	for name, v := range map[string]string{"unit": d.Unit, "job_id": d.JobID, "live_owner_proof": d.LiveOwnerProof} {
		if strings.Contains(v, "\x00") {
			return NewWireError("invalid_profile_demand",
				name+" is an opaque identity and must not contain NUL", severityHigh)
		}
	}
	for card := range d.LocalCardLeases {
		if card == "" {
			return NewWireError("invalid_profile_demand",
				"local_card_leases keys are card entry ids and must not be empty", severityHigh)
		}
	}
	return nil
}
