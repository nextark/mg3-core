package arbiter

// Wire refusal-state mapping (deliverable: internal bucket -> shared/spec/
// lease.json's RefusalState enum).
//
// The engine's DECISION carries the internal refusal buckets (types.go): they
// are strictly finer than the public taxonomy — priority_low (INV-arbiter-2:
// equal-or-better incumbent) and still_expiring (INV-arbiter-3: holder has not
// offered yield) are different decisions that the spec collapses into one
// `busy` state, whose sub-buckets are "qualifiers of these states and are
// contract-silent on the wire — no schema field carries them"
// (shared/spec/lease.json, RefusalState).
//
// The lease API's WIRE form carries the spec's closed RefusalState vocabulary
// and nothing else — one vocabulary owner (shared/spec/lease.json;
// docs/contracts/arbiter.md's refusal-state table is its prose form). The
// mapping is applied at the wire boundary of the API response (Result.
// MarshalJSON below — the exact bytes the gateway writes: wrapLeaseResult
// marshals the arbiter's Result verbatim), so an internal bucket can never
// pass through the lease API onto a caller's wire unmapped. Callers act on the
// wire state and the retry hint (docs/contracts/arbiter.md); the invariant
// suite acts on the finer decision buckets.
//
// The outcome states (granted/renewed/released/recorded) are their own wire
// values and pass through unchanged — except the acquire-side cooperative-
// yield outcome below, whose wire NAME is a refusal-table row.
//
//	yielded (outcome)  -> busy              the acquire response is the spec's
//	                                        Granted | Refused pair
//	                                        (RefusedResponse.state is the
//	                                        closed RefusalState enum, which
//	                                        carries no "yielded" value): no
//	                                        lease changes hands this call and
//	                                        the answer is the table's "the
//	                                        holder yields at its next job
//	                                        boundary" busy row
//
// The mapping table (each row justified by the spec table's documented
// meaning):
//
//	priority_low           -> busy              "busy (higher-or-equal)":
//	                                                  live lease held at
//	                                                  equal-or-better priority
//	still_expiring         -> busy              "busy (short-TTL retry)": the
//	                                                  holder keeps its lease and
//	                                                  has not offered yield
//	higher_priority_waiter -> busy              "busy (higher_priority_waiter)":
//	                                                  stronger same-card work
//	                                                  waits after release
//	not_ready              -> owner_unproven    the owner holds nothing the
//	                                                  arbiter can prove ("no
//	                                                  lease is held to release").
//	                                                  Renew already answers "no
//	                                                  lease is held to renew"
//	                                                  with owner_unproven — both
//	                                                  answers to "nothing is held
//	                                                  for this owner" are the
//	                                                  spec's owner_unproven
//	no_card                -> resource_mismatch wrong card identity — "fix the
//	                                                  request; never alias around
//	                                                  exact UUID/BDF"
//	                                                  (INV-arbiter-10: the
//	                                                  arbiter never aliases)
//	insufficient_vram      -> insufficient_vram free VRAM below the effective
//	                                                  floor, or unreadable
//	holder_unproven        -> holder_unproven   a stop/flip with no live backing
//	owner_unproven         -> owner_unproven    the claimed owner identity does
//	                                                  not verify live
//	deferred               -> deferred          flip hysteresis
//	fenced                 -> fenced            "fenced (drain_unproven)"
//	queue_busy             -> queue_busy        an active queue job holds the
//	                                                  card
//	stop_failed            -> stop_failed       the lifecycle wrapper did not
//	                                                  stop the resident
//	host_lock              -> host_ram_busy     the D19 naming: "a refusal for
//	                                                  unproven host admission is
//	                                                  reported as `host_ram_busy`,
//	                                                  never attributed to another
//	                                                  borrower"
//
// PARENT DECISION NEEDED: refusalKindOther — the arbiter's store-failure
// result ("store read failed", "store write failed", "waiting claim not
// durable", "waiting claim not withdrawn") has NO honest RefusalState value:
// it is an internal ERROR (the arbiter could not evaluate or persist), not one
// of the contract's caller-actionable refusals, and the enum carries no error
// state. It is deliberately left UNMAPPED (it stays `other` on the wire) so
// the mapping never invents a meaning; decide whether (a) the spec gains an
// error state, (b) such results leave the refusal taxonomy for the gateway's
// error envelope (writeError/internal_error), or (c) they map somewhere else.

import "encoding/json"

// refusalStateTable maps every internal refusal bucket that has an honest
// spec value onto shared/spec/lease.json's RefusalState enum. See the file
// comment for the per-row justification.
var refusalStateTable = map[string]string{
	refusalKindPriorityLow:          "busy",
	refusalKindStillExpiring:        "busy",
	refusalKindHigherPriorityWaiter: "busy",
	refusalKindNotReady:             "owner_unproven",
	refusalKindNoCard:               "resource_mismatch",
	refusalKindInsufficientVRAM:     "insufficient_vram",
	refusalKindHolderUnproven:       "holder_unproven",
	refusalKindOwnerUnproven:        "owner_unproven",
	refusalKindDeferred:             "deferred",
	refusalKindFenced:               "fenced",
	refusalKindQueueBusy:            "queue_busy",
	refusalKindStopFailed:           "stop_failed",
	refusalKindHostLock:             "host_ram_busy",
	refusalKindCardLocked:           "busy",
}

// refusalStateGaps names the internal buckets with NO honest spec value (the
// PARENT DECISION NEEDED above). They are the only buckets allowed to reach
// the wire unmapped, and the mapping suite pins that the set stays exactly
// this one bucket — a second gap is a decision nobody made.
var refusalStateGaps = map[string]bool{
	refusalKindOther: true,
}

// outcomeState maps the engine's non-refusal OUTCOME states whose wire NAME is
// not the engine's own (see the file comment's row). "yielded" is the only one:
// the spec's acquire response is GrantedResponse | RefusedResponse and
// RefusedResponse.state is the closed RefusalState enum, so the cooperative-
// yield outcome carries the refusal table's busy row on the wire. The Go-side
// State keeps "yielded" (the invariant suite acts on the finer outcome).
var outcomeState = map[string]string{
	"yielded": "busy",
}

// refusalState maps one internal refusal bucket onto the spec's RefusalState
// vocabulary. ok is false for a bucket with no honest spec value (the declared
// gaps) and for non-refusal states (the granted/renewed/released/recorded
// outcomes and any caller's own state), which pass through unchanged; the
// yielded outcome is handled by outcomeState above, not by this table.
func refusalState(kind string) (string, bool) {
	s, ok := refusalStateTable[kind]
	return s, ok
}

// MarshalJSON is the lease API's wire boundary for the refusal state: the
// JSON form of a Result (the contract's §Wire shape — its field tags ARE the
// wire) carries the spec's RefusalState vocabulary (and the yielded outcome's
// mapped busy name); the Go-side State keeps the engine's finer decision
// bucket. Everything else marshals exactly as declared (the copy type strips
// this method, so there is no recursion).
func (r Result) MarshalJSON() ([]byte, error) {
	type wireResult Result
	w := wireResult(r)
	w.State = WireState(w.State)
	return json.Marshal(w)
}

// WireState is the ONE mapping of an engine state onto the wire vocabulary:
// a refusal bucket's spec name (refusalStateTable), the yielded outcome's
// busy row, and every other state unchanged. Both lease dialects ask it. The
// spec's refusal words are the retired arbiter's own, so the legacy dialect
// (gateway/legacy_lease.go) carries exactly these: until 2026-11-11 it sent
// the internal buckets, and its client parked 300 s on `host_lock` and
// `priority_low`, names the retired arbiter never said.
func WireState(state string) string {
	if s, ok := refusalState(state); ok {
		return s
	}
	if s, ok := outcomeState[state]; ok {
		return s
	}
	return state
}
