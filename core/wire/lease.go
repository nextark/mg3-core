package wire

import (
	"crypto/rand"
	"fmt"
	"time"
)

// LeaseAcquire is the acquire action body of the lease HTTP API (the contract's
// §Wire acquire shape; shared/spec/lease.json's AcquireRequest is the frozen
// schema and this type is its Go mirror — its key set is EXACTLY the schema's
// closed property set and nothing else). It is the ONE Go owner of the acquire
// body: lifecycle.LeaseClient marshals it and the gateway's lease handler
// validates its fields, so the two ends cannot drift on the shape or on the
// priority rule below.
//
// The key set is closed (AcquireRequest is additionalProperties:false): the
// pre-existing `role` alias is gone at this boundary — the spec governs no role
// key. The demanded MODEL/DEVICE identity rides the DISCLOSED optional `unit`
// key (2026-10-29 parent decision closing gateway/lease.go's flagged spec gap;
// the profile.state / profile.demand / runtime.wake disclosed-addition
// precedent): the registered model key the request demands (the retired
// arbiter's target_unit) — never a card number, never a caller model name
// (INV-config-5). Absent = borrower admission (the old handler.py borrower
// surface); present = the named demand of the requester's own runtime lane.
//
// Priority is the job's ADMITTED priority carried UNCHANGED (INV-queue-4):
// admission clamps 1-5 (INV-queue-3 / job.json's Priority) and the lease
// boundary VALIDATES that value — it never re-clamps, re-floors, defaults or
// re-ranks it here. A body whose priority is outside 1-5 is rejected, never
// repaired (a silent repair at the lease would mint priority the admission
// never admitted).
type LeaseAcquire struct {
	Action     string `json:"action"`
	Card       string `json:"card"`
	Client     string `json:"client"`
	Priority   int    `json:"priority"`
	TTLSeconds int    `json:"ttl_secs"`
	Reason     string `json:"reason,omitempty"`
	MinVRAMMB  int    `json:"min_vram_mb,omitempty"`
	OwnerPID   int    `json:"owner_pid,omitempty"`
	JobID      string `json:"active_job_id,omitempty"`
	// Unit is the DISCLOSED optional demanded-runtime key (shared/spec/
	// lease.json's AcquireRequest.unit): the registered model key this
	// request demands. Empty = borrower admission.
	Unit string `json:"unit,omitempty"`
	// HostRAMBytes is an UNNAMED borrower's declared peak host-RAM need
	// (shared/spec/lease.json's AcquireRequest.host_ram_bytes, INV-arbiter-13):
	// decimal bytes, anon peak plus margin. Absent (0) = undeclared: the
	// borrower keeps INV-arbiter-12's blanket exclusion. A request naming a
	// unit never carries it: its model's config declares it.
	HostRAMBytes int64 `json:"host_ram_bytes,omitempty"`
	// Batch is the caller's batch hint (shared/spec/lease.json's
	// AcquireRequest.batch — the R3 disclosed addition,
	// docs/BATCH_RELEASE_PLAN.md): `{"id": "<string>", "more": true}`. The
	// `more` hint is what the arbiter's more-gap reads (Request.Batch): a
	// batch request that still has calls for the same model coming keeps its
	// model loaded for at most the card's batch_gap_secs, against a strictly
	// weaker waiter only. ID is an opaque batch identity (display/log only,
	// never keyed on). Absent or `more: false` = no hint: the R2 rule applies
	// at the job boundary (the card goes to the best waiter at once).
	Batch *Batch `json:"batch,omitempty"`
}

// Batch is the acquire body's optional batch hint object
// (shared/spec/lease.json's AcquireRequest.batch, R3). The arbiter's
// Request.Batch (core/control/arbiter's BatchHint) is its decision-side
// mirror; this is the WIRE shape the two ends cannot drift on.
type Batch struct {
	// ID is the caller's opaque batch identity (display/log only, never
	// keyed on — the arbiter never compares or ranks on it).
	ID string `json:"id,omitempty"`
	// More is the hint itself: more calls for the same model are coming,
	// so keep the model loaded for at most the card's batch_gap_secs after
	// this job ends, against a strictly weaker waiter.
	More bool `json:"more,omitempty"`
}

// LeaseRenew is the renew/heartbeat action body (shared/spec/lease.json's
// RenewRequest, its exact closed key set). ttl_secs and lease_phase are
// required by the schema: the TTL extension is the bounded one (INV-arbiter-9)
// and the explicit lease phase is part of the owner's liveness identity
// (INV-arbiter-1: PID + start-ticks plus an explicit phase). The renewal
// carries no card (RenewRequest forbids it: the lease identity addresses the
// lease) and no priority (renew reads the lease's RECORDED priority,
// INV-queue-4).
type LeaseRenew struct {
	Action     string `json:"action"`
	LeaseID    string `json:"lease_id"`
	TTLSeconds int    `json:"ttl_secs"`
	LeasePhase string `json:"lease_phase"`
	JobID      string `json:"active_job_id,omitempty"`
}

// LeaseRelease is the release action body (shared/spec/lease.json's
// ReleaseRequest, its exact closed key set: action and lease_id and nothing
// else — no card, no job, no ttl). The lease identity addresses the lease;
// the per-(client, job) waiting-claim cancel is the in-process arbiter surface
// (Release's Request.JobID), which the wire body does not govern.
type LeaseRelease struct {
	Action  string `json:"action"`
	LeaseID string `json:"lease_id"`
}

// LeaseID grammar (shared/spec/lease.json's LeaseId: the UUID shape; the exact
// minting grammar is contract-silent). Hand-rolled, never a regexp (the shape
// is fixed and small; identity.go's isUID is the codebase pattern).
// validLeaseID reports whether s is a spec-shaped LeaseId: the opaque lease
// handle the grant issues and every renew/release carries back. The 2026-10-28
// resolution of the recorded spec gap ("AcquireRequest.client vs the LeaseId
// UUID grammar") is that the handle is a TOKEN — UUID v4 (MintLeaseID) or the
// client-derived owner handle — never prose. Empty, >128 bytes, whitespace,
// control characters and punctuation outside [-._:] are refused.
func validLeaseID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.' || c == ':':
		default:
			return false
		}
	}
	return true
}

// ValidLeaseID reports whether s is a spec-shaped LeaseId (the UUID grammar).
func ValidLeaseID(s string) bool { return validLeaseID(s) }

// validLeaseMint reports whether s is one of the spec's TWO LeaseId MINTS
// (shared/spec/lease.json's LeaseId pattern, tightened 2026-10-29 to the two
// mints the wire carries): UUID v4 (MintLeaseID) or the retired arbiter
// reservation mint gpu-<client>-<12hex>. A bare name ("exec-lease",
// "service:mg3-probe") is a token in the looser validLeaseID grammar but is
// NEVER a lease identity — it is refused before a body that carries it is
// sent. Hand-rolled against the frozen pattern (validLeaseID's discipline):
// the UUID layout is fixed-width; the gpu mint is `gpu-` + 1..64 chars of
// [A-Za-z0-9_-] + `-` + exactly 12 lowercase hex (the pattern's $ anchors
// the tail, so the separator position and middle length are determined).
func validLeaseMint(s string) bool {
	// UUID v4 mint: 8-4-4-4-12 hex (case-insensitive), hyphens fixed.
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		ok := true
		for i := 0; i < 36 && ok; i++ {
			switch {
			case i == 8 || i == 13 || i == 18 || i == 23:
			case s[i] >= '0' && s[i] <= '9', s[i] >= 'a' && s[i] <= 'f', s[i] >= 'A' && s[i] <= 'F':
			default:
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	// Retired reservation mint: gpu-<client>-<12hex>; total length bounds
	// the client class to 1..64 chars (4 + 64 + 1 + 12 = 81).
	if len(s) < 18 || len(s) > 81 || s[:4] != "gpu-" || s[len(s)-13] != '-' {
		return false
	}
	for i := len(s) - 12; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	for i := 4; i < len(s)-13; i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	return true
}

// ValidLeaseMint reports whether s is one of the spec's two LeaseId mints
// (shared/spec/lease.json's LeaseId pattern). The presend identity gate
// (lifecycle.LeaseClient) validates its owner against exactly this before a
// request leaves the process.
func ValidLeaseMint(s string) bool { return validLeaseMint(s) }

// LeaseMintClient returns the client a reservation-mint lease id names
// (gpu-<client>-<12hex>: the client may itself contain dashes, only the
// trailing 12-hex mint is stripped), or "" for a UUID mint and for anything
// that is not a mint. It is the one reader of that grammar: the legacy route's
// holder echo and the arbiter's "same requester" rule both ask it.
func LeaseMintClient(s string) string {
	if !validLeaseMint(s) || len(s) < 18 || s[:4] != "gpu-" {
		return ""
	}
	return s[4 : len(s)-13]
}

// MintLeaseID mints one lease identity in the spec's LeaseId grammar (UUID v4
// shape from crypto/rand). The contract leaves the minting grammar silent, so
// the identity's OWNER mints it: the execution plane mints its own process's
// lease identity (never a committed constant, never a printed one) and the
// arbiter treats it as opaque. It never returns an empty id: a failed random
// read is a bug, and a half-minted identity would mint unprovable authority.
func MintLeaseID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("wire: lease identity mint failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// wordGrammar reports whether s is the contract's word grammar (the shared
// spec's ^[a-z][a-z0-9_]*$ on lease_phase / yield_reason / restore). Hand for
// the same reason as the LeaseId grammar.
func wordGrammar(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '_'):
		default:
			return false
		}
	}
	return true
}

// Admitted priority bounds (INV-queue-3 as amended 2026-12-14: admission
// admits 0-5 — 0 is the operator's P0 root lane; the lease boundary validates
// the admitted value against exactly these).
const (
	LeasePriorityMin = 0
	LeasePriorityMax = 5
)

// ValidateLeasePriority validates one admitted priority at the lease boundary.
// It REJECTS anything outside 0-5; it never clamps, defaults or re-ranks
// (INV-queue-4: the lease carries the admitted priority unchanged).
func ValidateLeasePriority(p int) error {
	if p < LeasePriorityMin || p > LeasePriorityMax {
		return NewWireError("invalid_lease_priority",
			fmt.Sprintf("lease priority %d is outside the admitted %d-%d (the lease boundary validates the admitted priority, it never re-decides it)",
				p, LeasePriorityMin, LeasePriorityMax), severityHigh)
	}
	return nil
}

// Validate checks the acquire body's own fields (the wire contract's required
// keys: action discrimination, exact card identity, the client rule, the
// admitted priority INV-queue-4 carries unchanged, and the bounded TTL input
// INV-arbiter-9 governs).
func (r LeaseAcquire) Validate() error {
	if r.Action != "acquire" {
		return NewWireError("invalid_lease_action",
			`lease acquire action must be "acquire"`, severityHigh)
	}
	if r.Card == "" {
		return NewWireError("invalid_lease_card",
			"lease acquire must name the exact card identity", severityHigh)
	}
	if r.Client == "" {
		return NewWireError("invalid_lease_client",
			"lease acquire must name its client", severityHigh)
	}
	if r.TTLSeconds < 1 {
		return NewWireError("invalid_lease_ttl",
			"lease acquire must carry a positive ttl_secs (AcquireRequest requires it; the card bounds refine it, never default it)", severityHigh)
	}
	if r.HostRAMBytes < 0 {
		return NewWireError("invalid_lease_host_ram",
			"lease acquire host_ram_bytes must be a positive byte count when present", severityHigh)
	}
	if r.HostRAMBytes > 0 && r.Unit != "" {
		return NewWireError("invalid_lease_host_ram",
			"a lease acquire naming a unit carries no host_ram_bytes: its model's config declares it (INV-arbiter-13)", severityHigh)
	}
	if r.Batch != nil && r.Batch.ID != "" && !ValidBatchID(r.Batch.ID) {
		return NewWireError("invalid_lease_batch",
			"lease acquire batch.id must be an opaque batch identity (1-128 chars of alphanumerics, dash, underscore, dot, colon)", severityHigh)
	}
	return ValidateLeasePriority(r.Priority)
}

// ValidBatchID reports whether s is a spec-shaped batch identity
// (AcquireRequest.batch.id, R3 — the chat ingress validates the same
// grammar at admission, one owner): the caller's opaque batch label,
// display/log only, never keyed on (the arbiter's BatchHint.ID). Alphanumerics
// plus -._:, 1-128 chars (the lease-id grammar's bounds and separators: a
// caller that mints ids out of its own job/uid vocabulary fits it).
func ValidBatchID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.' || c == ':':
		default:
			return false
		}
	}
	return true
}

// Validate checks the renew body against RenewRequest's required keys and
// governed grammars: the action discrimination, the LeaseId identity, the
// positive TTL extension and the explicit lease phase (INV-arbiter-1).
func (r LeaseRenew) Validate() error {
	if r.Action != "renew" {
		return NewWireError("invalid_lease_action",
			`lease renew action must be "renew"`, severityHigh)
	}
	if !validLeaseID(r.LeaseID) {
		return NewWireError("invalid_lease_id",
			"lease renew must carry the lease identity in the LeaseId grammar", severityHigh)
	}
	if r.TTLSeconds < 1 {
		return NewWireError("invalid_lease_ttl",
			"lease renew must carry a positive ttl_secs (RenewRequest requires it)", severityHigh)
	}
	if !wordGrammar(r.LeasePhase) {
		return NewWireError("invalid_lease_phase",
			"lease renew must carry its explicit lease phase (RenewRequest requires it; INV-arbiter-1 liveness)", severityHigh)
	}
	return nil
}

// Validate checks the release body against ReleaseRequest's closed key set:
// the action discrimination and the LeaseId identity, nothing else.
func (r LeaseRelease) Validate() error {
	if r.Action != "release" {
		return NewWireError("invalid_lease_action",
			`lease release action must be "release"`, severityHigh)
	}
	if !validLeaseID(r.LeaseID) {
		return NewWireError("invalid_lease_id",
			"lease release must carry the lease identity in the LeaseId grammar", severityHigh)
	}
	return nil
}

// Lease is the arbiter's response to a scheduling request. Its shape is
// documented in docs/contracts/arbiter.md. Only one field carries a result;
// the others are present when that result applies.
//
// Success (Accepted):
//
//	{"id":"<scoped job-id>","state":"accepted","lease_ttl_secs":N}
//
// Failure (Refused):
//
//	{"id":"<scoped job-id>","state":"refused","refusal":{...}}
//
// Failure (Yielded):
//
//	{"id":"<scoped job-id>","state":"yielded","yield":{...}}
type Lease struct {
	ID       string   `json:"id"`
	State    string   `json:"state"`
	LeaseTTL int      `json:"lease_ttl_secs,omitempty"`
	Refusal  *Refusal `json:"refusal,omitempty"`
	Yield    *Yield   `json:"yield,omitempty"`
}

// State values. Exactly one of LeaseTTL / Refusal / Yield is set to match the
// State.
const (
	LeaseAccepted = "accepted"
	LeaseRefused  = "refused"
	LeaseYielded  = "yielded"
)

// LeaseOutcome is a compact summary a caller can pattern-match on. It is
// derived from a Lease, never deserialized directly.
type LeaseOutcome struct {
	Accepted bool
	Refused  bool
	Yielded  bool
	Refusal  *Refusal
	Yield    *Yield
	LeaseTTL int
}

// Outcome reduces a Lease to a LeaseOutcome. An empty Lease yields a zero
// LeaseOutcome (Accepted=false), so callers can switch on it safely.
func (l Lease) Outcome() LeaseOutcome {
	o := LeaseOutcome{}
	switch l.State {
	case LeaseAccepted:
		o.Accepted = true
		o.LeaseTTL = l.LeaseTTL
	case LeaseRefused:
		o.Refused = true
		o.Refusal = l.Refusal
	case LeaseYielded:
		o.Yielded = true
		o.Yield = l.Yield
	}
	return o
}

// Refusal is the arbiter's explanation for refusing a lease.
type Refusal struct {
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Details *string   `json:"details,omitempty"`
	At      time.Time `json:"at"`
}

// LeaseRefusal reason codes. These are the stable vocabulary a caller may
// switch on. Unknown codes are preserved verbatim (see validateRefusalReason).
const (
	RefusalInsufficientVRAM = "insufficient_vram"
	RefusalFreshFlipHeld    = "fresh_flip_held"
	RefusalMaxConcurrency   = "max_concurrency"
	RefusalNoEligibleCard   = "no_eligible_card"
	RefusalExceededTTLRange = "exceeded_ttl_range"
	RefusalUnknown          = "unknown"
)

// LeaseYield is the arbiter's explanation for yielding a lease (it will try
// again later, e.g. a held card will flip soon).
type Yield struct {
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	RetryAt time.Time `json:"retry_at"`
}

// YieldReason codes.
const (
	YieldFlipPending    = "flip_pending"
	YieldRefreshPending = "refresh_pending"
	YieldUnknown        = "unknown"
)

// validateRefusalReason maps an arbitrary refusal reason string to the stable
// vocabulary. Known codes return themselves; anything else maps to
// RefusalUnknown while the original is preserved in the refusal's Details.
//
// This is the one place the package touches a domain vocabulary, and it does
// so defensively: it never rejects an unknown reason, it classifies it.
func validateRefusalReason(raw string) string {
	switch raw {
	case RefusalInsufficientVRAM, RefusalFreshFlipHeld, RefusalMaxConcurrency,
		RefusalNoEligibleCard, RefusalExceededTTLRange, RefusalUnknown:
		return raw
	default:
		return RefusalUnknown
	}
}
