package queue

import (
	"encoding/json"
	"strings"

	"github.com/nextark/mg3-core/core/wire"
)

// The prepared-reply state machine (INV-queue-2): a prepared slot is a durable
// but NEVER runnable reservation under a caller-stable job id, published to
// queued exactly once by its release, replaceable in place while non-runnable,
// and droppable into a marked terminal error (`prepared_abandoned:<reason>`,
// never a silent delete). The queue owns this state; the gateway validates the
// wire and projects these decisions onto the closed prepared rows
// (core/wire/prepared.go).
//
// The verbs mirror the old worker's prepared surface
// (backend/runtime_plane/core/workers/_prepared_jobs_context.py — the read-only
// the original) and answer the typed decisions converse/turn/prepared branches on:
//
//	Prepare          reserve | renew (payload replaced) | adopt (already
//	                 released, never re-minted) | terminal receipt
//	ReplacePrepared  replaced (still non-runnable) | already released (a
//	                 replacement NEVER re-runs a released job) | not prepared
//	ReleasePrepared  released (prepared -> queued, exactly once) | already
//	                 released (no-op receipt) | terminal receipt | not prepared
//	AbandonPrepared  abandoned (marked terminal error, payload dropped) |
//	                 already abandoned (idempotent) | already released | not
//	                 prepared
//
// State transitions (the only writes this file makes):
//
//	(prepare)      -            -> prepared
//	(replace)      prepared     -> prepared   (payload + admitted facts)
//	(release)      prepared     -> queued     (exactly once; heap add)
//	(abandon)      prepared     -> error      (prepared_abandoned:<reason>)
//
// Everything else answers a receipt of the CURRENT state and mutates nothing.
// Expiry is Recover's (prepared rows past the prepared-lease window CAS to the
// marked terminal error `prepared_expired`).

// PreparedReasonMaxChars is the durable side's abandon-reason bound (the old
// surface truncated every reason at 180 chars before recording it).
const PreparedReasonMaxChars = wire.PreparedReasonMaxChars

// PreparedAbandonMark prefixes the recorded error of an abandoned reservation:
// the marked terminal error callers detect (`already_abandoned`) by this mark.
const PreparedAbandonMark = "prepared_abandoned:"

// PreparedMintInfix is the server-minted prepared id's stable token (the old
// call shape: `prepare(payload, job_id="")` lets the durable side mint one).
// Minted ids are `<subject scope>-prep-v1-<16 hex>` — inside the JobId grammar
// (shared/spec/job.json) so a client can hand the id back on every later verb.
const PreparedMintInfix = "prep-v1"

// PreparedFacts are the admitted facts a prepared row derives from its payload
// (the old worker derived them from the job dict at every payload install; the
// amended ladder rules the priority — INV-queue-3: declared 0-5 honored
// exactly, else the persona's `priority.default`; declared 0 is the operator's
// P0 root lane, admitted only from a root-lane persona).
type PreparedFacts struct {
	// Persona is the payload's routing identity (card chain, INV-queue-15).
	// Empty is allowed (the old call shape): a prepared row with no persona
	// has no chain and takes the fail-safe legacy dispatch.
	Persona string
	// SessionID is the owning session (the payload's `session_id`).
	SessionID string
	// JobClass is the routing + display label (never a scheduling input).
	JobClass string
	// NamedModel is the explicit profile demand (INV-queue-14), if any.
	NamedModel string
	// Priority is the declared priority proposal (the payload's
	// `queue_priority`, else its `priority`); nil = no declaration -> the
	// persona's default rules.
	Priority *int
}

// PrepareInput is one prepared reservation request.
type PrepareInput struct {
	// Subject is an optional opaque caller label (routing/display only; no
	// auth since the 2026-10-28 ruling). The minted id's scope reads it when
	// present.
	Subject string
	// JobID is the caller-stable event-scoped id; empty lets the queue mint
	// one (the old call shape).
	JobID string
	// Payload is the preserved worker payload (stored verbatim).
	Payload json.RawMessage
	// Facts are the admitted facts derived from the payload.
	Facts PreparedFacts
}

// PreparedKind is one prepared state-machine decision (typed string: control
// flow switches on the enum, never a raw literal).
type PreparedKind string

const (
	// PreparedReserved: a fresh reservation was minted (status prepared).
	PreparedReserved PreparedKind = "reserved"
	// PreparedRenewed: an existing prepared reservation was renewed (its
	// payload was replaced — the old reuse path).
	PreparedRenewed PreparedKind = "renewed"
	// PreparedReplaced: the payload replacement landed on a prepared slot.
	PreparedReplaced PreparedKind = "replaced"
	// PreparedReleased: the release published the slot to queued (once).
	PreparedReleased PreparedKind = "released"
	// PreparedAbandoned: the abandon dropped the reservation into its marked
	// terminal error.
	PreparedAbandoned PreparedKind = "abandoned"
	// PreparedAlreadyAbandoned: an idempotent repeat abandon (receipt).
	PreparedAlreadyAbandoned PreparedKind = "already_abandoned"
	// PreparedAlreadyReleased: the slot is queued/running/done — never
	// re-minted, never re-released, never replaced.
	PreparedAlreadyReleased PreparedKind = "already_released"
	// PreparedTerminal: the slot is a terminal generation (error/cancelled);
	// prepare/release answer its typed terminal receipt.
	PreparedTerminal PreparedKind = "terminal"
	// PreparedNotPrepared: the named rejection for a slot that is not
	// prepared (missing row or a state the verb refuses).
	PreparedNotPrepared PreparedKind = "not_prepared"
	// PreparedRefused: an admission refusal (subject/persona/capacity) — the
	// gateway answers the stable admission envelope for it, never a state row.
	PreparedRefused PreparedKind = "refused"
	// PreparedDurableFailure: the store write failed — nothing changed. The
	// gateway answers the typed row (`code: durable_persistence_failed`, fixed
	// copy only; Err's text is never serialized).
	PreparedDurableFailure PreparedKind = "durable_failure"
)

// PreparedResult is one prepared state-machine decision: the Kind, the durable
// row as the queue read it (nil when no row exists), and the recorded abandon
// reason (real or prior) on the abandon verbs. Err carries the typed cause for
// PreparedRefused / PreparedDurableFailure; its text is never serialized.
type PreparedResult struct {
	Kind   PreparedKind
	Job    *Job
	Reason string
	// Retryable reports an admission refusal the caller may retry later (the
	// capacity refusal: the queue refused without losing the request).
	Retryable bool
	Err       error
}

func preparedFailure(jobID string, err error) PreparedResult {
	return PreparedResult{Kind: PreparedDurableFailure, Err: err}
}

// validatePreparedFacts rules the payload-derived admitted facts at the
// admission boundary (the Admit API's declaration rule): a named-but-unknown
// persona and a declared priority outside 0-5 are named refusals, never a
// silent no-chain dispatch or a repaired proposal. Declared 0 is the operator's
// P0 root lane: admitted only from a root-lane persona (queue.root_lane_personas),
// the same named refusal Admit answers — a prepared row never mints priority
// the admission never admitted.
func (q *Queue) validatePreparedFacts(facts PreparedFacts) error {
	if facts.Persona != "" {
		if _, ok := q.reg.Persona(facts.Persona); !ok {
			return newAdmissionError("persona", "unknown persona "+facts.Persona)
		}
	}
	if facts.Priority != nil && (*facts.Priority < 0 || *facts.Priority > 5) {
		return newAdmissionError("priority", "declared priority must be 0-5")
	}
	if facts.Priority != nil && *facts.Priority == 0 && !q.reg.IsRootLanePersona(facts.Persona) {
		return newAdmissionError("priority",
			"declared priority 0 is the operator's root lane and is admitted only from a root-lane persona (queue.root_lane_personas); never a persona default")
	}
	return nil
}

// Prepare reserves a durable NON-RUNNABLE reply job under the caller-stable id
// (or mints one), renews an existing prepared reservation by replacing its
// payload (the old reuse path), and adopts an already-released or terminal row
// as its typed receipt — a retry NEVER mints a second job (INV-queue-1).
func (q *Queue) Prepare(in PrepareInput) PreparedResult {
	defer q.syncDemand()
	if err := q.validatePreparedFacts(in.Facts); err != nil {
		return PreparedResult{Kind: PreparedRefused, Err: err}
	}
	now := float64(q.clock.Now().Unix())
	jobID := strings.TrimSpace(in.JobID)
	if jobID == "" {
		minted, err := preparedMintID(in.Subject)
		if err != nil {
			return PreparedResult{Kind: PreparedRefused, Err: err}
		}
		jobID = minted
	} else if !wire.ValidPreparedJobID(jobID) {
		// Defense in depth: the gateway validates the wire grammar first.
		return PreparedResult{Kind: PreparedRefused, Err: newAdmissionError("job_id", "prepared job id is not in the JobId grammar")}
	}

	// Identity first (INV-queue-1): an existing row is adopted or renewed,
	// never re-minted.
	if j, ok, gerr := q.store.findByID(jobID); gerr != nil {
		return preparedFailure(jobID, gerr)
	} else if ok {
		switch j.Status {
		case StatusPrepared:
			// Renew: the payload (and its admitted facts) are replaced — the
			// old worker's reuse_prepared_payload_durably path.
			// The renewed payload's session is the row's one R1 fact, as at
			// the mint below: the classification moves with it.
			updated, ok2, cerr := q.store.cas(jobID,
				`UPDATE jobs SET payload=?, role=?, session_id=?, interactive=?, job_class=?, named_model=?, priority=?, updated_at=?,
				 prompt_estimate=?, max_output_tokens=?
				 WHERE job_id=? AND status='prepared'`,
				rawOrZero(in.Payload), nullStringArg(in.Facts.Persona), nullStringArg(in.Facts.SessionID),
				boolZero(in.Facts.SessionID != ""),
				nullStringArg(in.Facts.JobClass), nullStringArg(in.Facts.NamedModel),
				rulePriority(in.Facts.Priority, q.personaDefault(in.Facts.Persona)), now,
				nullPositive(wire.EstimatePromptTokens(in.Payload)), nullPositive(wire.DeclaredOutputTokens(in.Payload)), jobID)
			if cerr != nil {
				return preparedFailure(jobID, cerr)
			}
			if ok2 {
				return PreparedResult{Kind: PreparedRenewed, Job: &updated}
			}
			// Lost the CAS to a concurrent transition: re-read and answer the
			// current state (never a second mint).
			return q.prepareAdopt(jobID)
		case StatusQueued, StatusRunning, StatusDone:
			return PreparedResult{Kind: PreparedAlreadyReleased, Job: &j}
		default:
			// error/cancelled: a terminal generation is its own receipt.
			return PreparedResult{Kind: PreparedTerminal, Job: &j}
		}
	}

	// Mint: a full queue refuses a NEW reservation with a retryable refusal
	// (the queue Capacity rule) and never blocks or drops a durable row. Only
	// work at its priority or stronger counts (Admit's rule).
	if held, cerr := q.store.countHoldableAtOrAbove(rulePriority(in.Facts.Priority, q.personaDefault(in.Facts.Persona))); cerr != nil {
		return preparedFailure(jobID, cerr)
	} else if held >= Capacity {
		return PreparedResult{Kind: PreparedRefused, Retryable: true, Err: newCapacityError()}
	}
	j := Job{
		JobID:      jobID,
		Subject:    in.Subject,
		Persona:    in.Facts.Persona,
		Capability: q.capabilityFor(in.Facts.Persona),
		Priority:   rulePriority(in.Facts.Priority, q.personaDefault(in.Facts.Persona)),
		Status:     StatusPrepared,
		QueuedAt:   now,
		SessionID:  in.Facts.SessionID,
		JobClass:   in.Facts.JobClass,
		NamedModel: in.Facts.NamedModel,
		// The R1 classification for a prepared row (docs/BATCH_RELEASE_PLAN.md
		// item 1): the payload's session fact is the one the prepared surface
		// carries — a prepared job with a session is his coding (interactive),
		// whatever its persona; a sessionless prepared job is batch. The chat
		// family never prepares (its admission releases prepared in place), so
		// the gateway's persona-level R1 list has no prepared-row reader.
		Interactive: in.Facts.SessionID != "",
		Payload:     in.Payload,
		UpdatedAt:   now,
		// INV-queue-15's fit facts, measured once here (fit.go).
		PromptEstimate:  wire.EstimatePromptTokens(in.Payload),
		MaxOutputTokens: wire.DeclaredOutputTokens(in.Payload),
	}
	if err := q.store.insert(j, now); err != nil {
		return preparedFailure(jobID, err)
	}
	return PreparedResult{Kind: PreparedReserved, Job: &j}
}

// prepareAdopt answers the current durable receipt after a lost prepare CAS.
func (q *Queue) prepareAdopt(jobID string) PreparedResult {
	j, ok, err := q.store.findByID(jobID)
	if err != nil {
		return preparedFailure(jobID, err)
	}
	if !ok {
		return PreparedResult{Kind: PreparedNotPrepared}
	}
	switch j.Status {
	case StatusPrepared:
		return PreparedResult{Kind: PreparedRenewed, Job: &j}
	case StatusQueued, StatusRunning, StatusDone:
		return PreparedResult{Kind: PreparedAlreadyReleased, Job: &j}
	default:
		return PreparedResult{Kind: PreparedTerminal, Job: &j}
	}
}

// ReplacePrepared durably replaces one non-runnable payload (and the admitted
// facts derived from it). It NEVER touches a released job (a replacement after
// release answers `already_released` with the slot's current state) and never
// runs the job. A failed call changes nothing; the caller may retry.
func (q *Queue) ReplacePrepared(jobID string, payload json.RawMessage, facts PreparedFacts) PreparedResult {
	defer q.syncDemand()
	if err := q.validatePreparedFacts(facts); err != nil {
		return PreparedResult{Kind: PreparedRefused, Err: err}
	}
	jobID = strings.TrimSpace(jobID)
	now := float64(q.clock.Now().Unix())
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET payload=?, role=?, session_id=?, interactive=?, job_class=?, named_model=?, priority=?, updated_at=?,
		 prompt_estimate=?, max_output_tokens=?
		 WHERE job_id=? AND status='prepared'`,
		rawOrZero(payload), nullStringArg(facts.Persona), nullStringArg(facts.SessionID),
		boolZero(facts.SessionID != ""),
		nullStringArg(facts.JobClass), nullStringArg(facts.NamedModel),
		rulePriority(facts.Priority, q.personaDefault(facts.Persona)), now,
		nullPositive(wire.EstimatePromptTokens(payload)), nullPositive(wire.DeclaredOutputTokens(payload)), jobID)
	if err != nil {
		return preparedFailure(jobID, err)
	}
	if !ok {
		return q.notPreparedOrReleased(jobID, false)
	}
	return PreparedResult{Kind: PreparedReplaced, Job: &j}
}

// ReleasePrepared publishes a prepared job exactly once (INV-queue-2): the one
// real release crosses prepared -> queued and joins the dispatch heap. A
// repeat release is a no-op receipt (`already_released`, never a re-run); a
// terminal row answers its typed terminal receipt (the old durable side); a
// slot that is not prepared is the named rejection.
func (q *Queue) ReleasePrepared(jobID string) PreparedResult {
	defer q.syncDemand()
	jobID = strings.TrimSpace(jobID)
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='queued', updated_at=? WHERE job_id=? AND status='prepared'`,
		float64(q.clock.Now().Unix()), jobID)
	if err != nil {
		return preparedFailure(jobID, err)
	}
	if !ok {
		return q.notPreparedOrReleased(jobID, true)
	}
	q.heap.add(jobID)
	q.notifyWakes() // the released row is dispatchable now: wake the pumps
	return PreparedResult{Kind: PreparedReleased, Job: &j}
}

// AbandonPrepared drops only an unreleased reservation into its marked
// terminal error (`prepared_abandoned:<reason>` — never a silent delete) and
// drops the reserved payload with it. It refuses released jobs (an uncertain
// release is safe: a live job is never taken down); a repeat abandon is
// idempotent (`already_abandoned`, carrying the prior reason).
func (q *Queue) AbandonPrepared(jobID, reason string) PreparedResult {
	defer q.syncDemand()
	jobID = strings.TrimSpace(jobID)
	reason = preparedReason(reason)
	now := float64(q.clock.Now().Unix())
	j, ok, err := q.store.cas(jobID,
		`UPDATE jobs SET status='error', error=?, payload=NULL, finished_ts=?, updated_at=? WHERE job_id=? AND status='prepared'`,
		PreparedAbandonMark+reason, now, now, jobID)
	if err != nil {
		return preparedFailure(jobID, err)
	}
	if !ok {
		current, found, cerr := q.store.findByID(jobID)
		if cerr != nil {
			return preparedFailure(jobID, cerr)
		}
		if !found {
			return PreparedResult{Kind: PreparedNotPrepared}
		}
		switch current.Status {
		case StatusQueued, StatusRunning, StatusDone:
			return PreparedResult{Kind: PreparedAlreadyReleased, Job: &current}
		case StatusError:
			if marked, ok := strings.CutPrefix(current.Error, PreparedAbandonMark); ok {
				return PreparedResult{Kind: PreparedAlreadyAbandoned, Job: &current, Reason: marked}
			}
		}
		return PreparedResult{Kind: PreparedNotPrepared, Job: &current}
	}
	// The abandon receipt carries the marked error its own transition just
	// wrote (the contract reads the reason back off the returned row): mirror
	// the value in memory — the rowcount proved the write, no second read of
	// the blob.
	j.Error = PreparedAbandonMark + reason
	q.heap.remove(jobID)
	return PreparedResult{Kind: PreparedAbandoned, Job: &j, Reason: reason}
}

// notPreparedOrReleased classifies a lost prepared CAS for the replace/release
// verbs: a queued/running/done row is the `already_released` receipt (release
// receipts carry the current status; the release verb also answers the typed
// terminal receipt for a terminal row, the old durable side's shape).
func (q *Queue) notPreparedOrReleased(jobID string, releaseShape bool) PreparedResult {
	current, found, err := q.store.findByID(jobID)
	if err != nil {
		return preparedFailure(jobID, err)
	}
	if !found {
		return PreparedResult{Kind: PreparedNotPrepared}
	}
	switch current.Status {
	case StatusQueued, StatusRunning, StatusDone:
		return PreparedResult{Kind: PreparedAlreadyReleased, Job: &current}
	case StatusError, StatusCancelled:
		if releaseShape {
			return PreparedResult{Kind: PreparedTerminal, Job: &current}
		}
	}
	return PreparedResult{Kind: PreparedNotPrepared, Job: &current}
}

// preparedReason truncates one abandon reason to the durable side's bound and
// defaults an empty one (the old worker's `str(reason or "abandoned")[:180]`).
func preparedReason(reason string) string {
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "abandoned"
	}
	if len(r) > PreparedReasonMaxChars {
		r = r[:PreparedReasonMaxChars]
	}
	return r
}

// preparedMintID mints one server-side prepared identity in the JobId grammar:
// `<scope>-prep-v1-<16 hex>`, with the sanctioned random suffix (the contract
// names job-id suffixes as the one place randomness is allowed). The scope is
// the caller label's folded spelling when one is supplied, else the fixed
// job-id scope (no auth since the 2026-10-28 ruling: the label is optional).
func preparedMintID(label string) (string, error) {
	scope, err := wire.SanitizeJobScope(jobScopeName(label))
	if err != nil {
		return "", newAdmissionError("subject", "invalid label for a job-id: "+err.Error())
	}
	frag, err := randomHex(16)
	if err != nil {
		return "", newAdmissionError("subject", "cannot generate prepared job-id suffix")
	}
	return scope + "-" + PreparedMintInfix + "-" + frag, nil
}
