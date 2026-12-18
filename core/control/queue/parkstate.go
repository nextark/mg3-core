package queue

// Park state model (D6, §4C — the park-before-eviction handshake's QUEUE-SIDE
// states). The queue's obligation is to MODEL the handshake and to credit
// capacity only after the acknowledgement:
//
//   - A PARK is not a terminal: the job stays running (its generation is
//     intact at the engine-safe boundary), its slot is still logically
//     occupied, and its KV charge still stands. The queue gains NO new status:
//     parking is not reachable on three slots with the current engine (the
//     §1.3 engine dependency — "Keep the rollout closed until this case has
//     a working implementation").
//   - The closed outcome set: park_ack_ok, park_ack_failed, park_ack_stale,
//     park_ack_duplicate, park_ack_timeout. A park acknowledgement binds the
//     operation to the engine incarnation, the attempt, the checkpoint
//     identity and the requested release (§4C); the outcomes below are the
//     handshake's answers, reconciled uncertain ones by operation ID.
//   - The rule: ONLY park_ack_ok credits capacity — and only TOKENS (the
//     released KV is a budgetRoom-side fact for the elastic packet; the
//     credit is the released amount, keyed by the operation's requested
//     release). NEVER a slot, NEVER a claim release: the generation
//     opportunity is not park-reclaimable — "Parking idle KV can release
//     tokens; it cannot create a generation opportunity already promised to
//     another coder". A failed/stale/duplicate/timeout ack releases ZERO.
//   - Idempotence: a duplicate ok credits once (keyed by operation ID —
//     "Reconcile uncertain outcomes by operation ID").
//   - The named wait: "no safe victim or parking room" is a DECLARED hold
//     reason for the elastic packet's dispatch. DECLARED, NOT LIVE on three
//     slots: no producer exists yet — the engine cannot park; the elastic
//     packet is the producer. The state machine is pure (no I/O, no store,
//     no wire frames): the elastic packet calls it as its contract.
//
// The file is a pure state machine the elastic packet can call: the outcome →
// credit table below IS the contract (docs/contracts/queue.md's park-wait
// vocabulary row; docs/design/GRACE.md's park-wait row).

// ParkAckOutcome is the closed set of a park handshake's answers (§4C).
type ParkAckOutcome string

const (
	// ParkAckOK is the POSITIVE acknowledgement: the engine confirms a
	// restorable checkpoint AND the actual released resources. The only
	// outcome that credits capacity — and only TOKENS.
	ParkAckOK ParkAckOutcome = "park_ack_ok"
	// ParkAckFailed: the engine could not park (no restorable checkpoint, or
	// the release failed). Releases ZERO.
	ParkAckFailed ParkAckOutcome = "park_ack_failed"
	// ParkAckStale: the acknowledgement names a stale incarnation/attempt/
	// checkpoint (the operation's identity no longer holds). Releases ZERO.
	ParkAckStale ParkAckOutcome = "park_ack_stale"
	// ParkAckDuplicate: the acknowledgement duplicates an operation already
	// reconciled (keyed by operation ID). Releases ZERO — a duplicate credits
	// nothing, ever.
	ParkAckDuplicate ParkAckOutcome = "park_ack_duplicate"
	// ParkAckTimeout: the acknowledgement never arrived within the bound.
	// Releases ZERO (the uncertain outcome reconciles by operation ID; until
	// then the capacity stands).
	ParkAckTimeout ParkAckOutcome = "park_ack_timeout"
)

// ParkHoldNoVictim is the NAMED WAIT for the elastic packet's dispatch:
// "no safe victim or parking room" (§4C: "Report a named wait when no safe
// victim or parking room exists"). DECLARED, NOT LIVE on three slots: no
// producer exists yet — the engine cannot park (the §1.3 engine dependency);
// the elastic packet is the producer. Declaring the name here is the
// contract's half: the hold vocabulary's row exists (docs/design/GRACE.md §4,
// docs/contracts/queue.md) so the elastic packet builds against it.
const ParkHoldNoVictim = "park_wait_no_victim"

// ParkCredit is what a park acknowledgement may release — TOKENS ONLY, never
// a slot, never a claim (D6's rule; §4C: "Parking idle KV can release tokens;
// it cannot create a generation opportunity already promised to another
// coder"). The elastic packet's budgetRoom side consumes Tokens; the Slot and
// ClaimRelease fields exist to make the rule explicit and to pin its
// negation (they are always zero — a park NEVER releases them).
type ParkCredit struct {
	// Tokens is the released KV amount credited on a positive acknowledgement
	// (the operation's requested release — the elastic packet's figure).
	Tokens int
	// Slot is ALWAYS zero: the generation opportunity is not park-reclaimable.
	Slot int
	// ClaimRelease is ALWAYS zero: a claim is never park-released.
	ClaimRelease int
}

// ParkCreditFor is the rule function (the state machine's whole body): the
// outcome → credit mapping. ONLY ParkAckOK credits, and only TOKENS (the
// requested release); every other outcome releases zero. A duplicate ok is
// keyed by the caller's operation ID (the reconciliation's own map — the
// state machine is pure and stateless by design: idempotence is the caller's
// keyed ledger's job, the machine's half is that a duplicate NEVER credits:
// ParkAckDuplicate releases zero even when the underlying operation succeeded
// once before).
func ParkCreditFor(outcome ParkAckOutcome, requestedRelease int) ParkCredit {
	switch outcome {
	case ParkAckOK:
		if requestedRelease < 0 {
			requestedRelease = 0
		}
		return ParkCredit{Tokens: requestedRelease}
	default:
		// failed / stale / duplicate / timeout (and any unknown outcome:
		// the closed set's fail-safe — an unknown answer releases nothing).
		return ParkCredit{}
	}
}
