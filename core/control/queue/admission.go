package queue

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Admission is the API the gateway will call (Go interface, no HTTP):
// admit(idempotency_uid, persona, declared priority, payload) -> receipt.
//
// INV-queue-3 (the amended priority ruling, operator 2026-10-28; amended
// 2026-12-14 for the P0 root lane) lives here: a declared priority 0-5 is
// honored exactly; with no declaration the selected persona's
// `priority.default` from the config registry rules; nothing else. Declared 0
// is the operator's P0 root lane: it is admitted only from a root-lane persona
// (queue.root_lane_personas — Admit's named refusal) and can NEVER be a
// persona default (rulePriority floors an absent/invalid default to 3).
// INV-queue-5 (aging) applies later at dispatch ordering; this ruling is the
// admission-time value carried on the lease (INV-queue-4).

// AdmitInput is one admission request.
type AdmitInput struct {
	// Subject is an optional opaque caller label carried through untouched
	// (routing/display only). Since the 2026-10-28 operator ruling there is no
	// authentication: nothing keys on this field and it is never validated.
	Subject string
	// UID is the idempotency uid. Empty => ordinary non-idempotent enqueue.
	// When present it IS the durable identity: a retry with the same uid adopts
	// the existing job/receipt, keyed on the uid alone (no subject).
	UID string
	// Persona is the persona name: identity, capability and card-chain routing
	// read it. The priority ruling reads only its `priority.default` — the
	// fallback when no priority is declared.
	Persona string
	// Priority is the declared priority override. nil => the persona's
	// configured default (rulePriority). A declared value must be 0-5 and is
	// honored exactly (Admit rejects out-of-range declarations); declared 0 is
	// the operator's P0 root lane, admitted only from a root-lane persona
	// (Admit's queue.root_lane_personas gate).
	Priority *int
	// BackgroundOnly: the purpose may never be interactive. It carries NO
	// priority ruling and is retained as a declared request property for
	// routing/display only.
	BackgroundOnly bool
	// Purpose is the job_class / purpose label (routing/display only — pure
	// priority §5b: it never enters the ordering key or the priority ruling).
	Purpose string
	// SessionID is the owning session.
	SessionID string
	// NativeSession is the actual native session (the x-opencode-session-id
	// header, INV-gateway-9): an advisory identity carried on the durable row,
	// never part of the canonical receipt identity. Empty = none.
	NativeSession string
	// Repository is the repository identity of the admission.
	Repository string
	// NamedModel is the model the request names (INV-queue-14): an opaque
	// identity, compared never interpreted. A job that names a model waits in
	// the `named_model_not_loaded` correctness hold until exactly that profile is
	// loaded on its slot — never dispatched-then-failed at preflight. Empty =
	// the job names no model (unaffected).
	NamedModel string
	// Interactive is the R1 classification (docs/BATCH_RELEASE_PLAN.md item 1):
	// true only for HIS coding (a native or fork session) or his chat (a
	// configured `interactive_personas` persona). Every other job is BATCH.
	// The gateway computes it at admission (buildAdmitInput); the queue stores
	// it on the durable row so recovery and the arbiter's holder view read the
	// same fact. A render job's admission leaves it false (render is always
	// batch).
	Interactive bool
	// Payload is the request body.
	Payload json.RawMessage
}

// AdmitResult is the admission decision: the durable job (a receipt) and, for a
// prepared job, whether the caller must ReleasePrepared before it is runnable.
type AdmitResult struct {
	Job      *Job
	Prepared bool
	// Adopted reports this was a retry of an existing identity (INV-queue-1).
	Adopted bool
	// Error records a rejection; nil on success.
	Error error
	// Retryable reports the rejection is retryable: the queue refused (e.g. a
	// full queue) without losing the request. The caller may admit again later.
	Retryable bool
}

// AdmissionError is a named admission rejection (unknown persona, bad uid, …).
type AdmissionError struct {
	Field   string
	Message string
}

func (e *AdmissionError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

func newAdmissionError(field, msg string) *AdmissionError {
	return &AdmissionError{Field: field, Message: msg}
}

// ErrCapacity is the admission rejection when the queue is full. It is a
// retryable refusal (queue Capacity bullet): the caller may admit again later,
// and the queue never blocks or drops a durable row. The queue rejects only
// *new* (non-idempotent) admits — a retry of an existing identity adopts under
// INV-queue-1 and is never capacity-refused.
type capacityError struct {
	Message string
}

func (e *capacityError) Error() string { return e.Message }

func newCapacityError() *capacityError {
	return &capacityError{Message: "queue is full: capacity exceeded"}
}

// Capacity is the v1 max number of jobs that may wait (queued + prepared) at a
// new job's priority or stronger. Running/in-flight rows are excluded (they
// reserve headroom), and weaker rows never count against a stronger job: a
// P1 is refused only by 100 waiting P1s, a P5 by 100 waiting rows of any band.
// The contract names 100 as the v1 default; the queue reads it from here so the
// cap is a single named reader, not a magic constant on the request path.
const Capacity = 100

// DefaultPriority is the ordinary default priority: the fallback when neither
// the request nor the selected persona declares one (the pre-ruling ordinary
// default P3, kept as the config-absent fallback). It is the ONLY priority
// constant besides the 0-5 scale bounds: the ladder owns nothing else.
const DefaultPriority = 3

// rulePriority applies the INV-queue-3 priority ladder (operator ruling
// 2026-10-28, amended 2026-12-14 for the P0 root lane). The ladder is complete
// and label-blind — it reads the declared value and the selected persona's
// `priority.default`, and nothing else (no job_class, no interactive mint, no
// P2 cap, no lane bounds). Decision table:
//
//	declared | admitted | why
//	0..5     | declared | honored exactly; nothing re-floors or caps it (0 = the operator's root lane, Admit's allowlist gates it)
//	none     | persona  | the selected persona's priority.default
//	none     | 3        | DefaultPriority when the persona declares none
//
// A declared value is validated 0-5 at the ruling boundary (defense in depth:
// the Admit API rejects out-of-range declarations before this runs) and is
// NEVER re-floored or capped by anything. A persona default can NEVER be 0:
// an absent or out-of-range default falls back to DefaultPriority (3), so only
// a DECLARATION can ever read 0. Aging (INV-queue-5) is applied later, to the
// ordering key only.
func rulePriority(declared *int, personaDefault int) int {
	if declared != nil {
		v := *declared
		if v < 0 {
			v = 0
		}
		if v > 5 {
			v = 5
		}
		return v
	}
	if personaDefault >= 1 && personaDefault <= 5 {
		return personaDefault
	}
	return DefaultPriority
}

// deriveJobID builds the deterministic job-id for an identity (INV-queue-1).
// The idempotency uid ALONE is the durable identity (operator ruling
// 2026-10-28: no subject): a retry with the same uid derives the same id and
// adopts the same row whatever else it carries. A non-idempotent request has
// no durable identity, so its fragment is a fresh random suffix (the contract
// names job-id suffixes as the one place randomness is allowed). The form is
// the canonical `<scope>-<64 hex>` (docs/contracts/gateway.md).
//
// Scoped identity families (the reference's idempotent-admission contract,
// the kernel tree core/gateway/idempotent_async.py): a uid'd admission whose
// resolved PERSONA names a family mints that family's stable identity —
// `<family-prefix><sha256(canonical identity)>` — exactly as the caller's
// own identity verifier derives it (the persona_a client's
// mg3_client.submission_identity pins `persona-p-async-v1-<sha256 of the
// canonical {"version":1,"authenticated_subject","idempotency_uid"}>`).
// The `authenticated_subject` value is a FIXED PER-FAMILY CONTRACT CONSTANT
// (the documented subject the family's callers verify), NOT a resurrected
// subject/auth system: nothing here authenticates or keys on a caller. A
// uid'd admission outside every family keeps the uid-alone derivation.
func deriveJobID(uid, persona string) (string, error) {
	if uid == "" {
		frag, err := randomHex(jobIDFragmentLen)
		if err != nil {
			return "", newAdmissionError("uid", "cannot generate job-id suffix")
		}
		return JobIDScope + "-" + frag, nil
	}
	if fam, ok := scopedIdentityFamilies[persona]; ok {
		sum := sha256.Sum256(scopedIdentityDigestInput(uid, fam.subject))
		return fam.prefix + hex.EncodeToString(sum[:]), nil
	}
	sum := sha256.Sum256([]byte(uid))
	return JobIDScope + "-" + hex.EncodeToString(sum[:]), nil
}

// scopedIdentityFamily is one idempotent-admission identity family: the stable
// job-id prefix and the fixed `authenticated_subject` constant the family's
// identity digest hashes (see deriveJobID). The two constants below are the
// reference contract's scoped families whose subjects are pinned by callers
// (idempotent_async.py external_idempotent_job_id / external_idempotent_job_id;
// the persona_a client's config/mg3_async_admission.json subject and its
// submission_identity allowed set are exactly these two strings). The digest
// input and prefix must never drift from those callers' own derivation — they
// verify the minted id byte-for-byte.
var scopedIdentityFamilies = map[string]scopedIdentityFamily{
	"persona-p":   {prefix: "persona-p-async-v1-", subject: "service:mg3-chat"},
	"persona_n": {prefix: "persona_n-async-v1-", subject: "service:persona_n"},
}

type scopedIdentityFamily struct {
	prefix  string
	subject string
}

// NOTE (coupling): the subject constants mirror the CALLERS' frozen policy
// subjects verbatim (persona_a's config/mg3_async_admission.json `subject`
// pins "service:mg3-chat" and its submission_identity accepts only these
// two spellings). A policy change on the client side is a loud mismatch here —
// update these constants with it.

// scopedIdentityDigestInput renders the exact bytes the reference family
// derivations hash (idempotent_async.py: `json.dumps({"version": 1,
// "authenticated_subject": <subject>, "idempotency_uid": uid},
// sort_keys=True, separators=(",", ":"), allow_nan=False).encode()`): one
// compact JSON object with member names sorted. encoding/json marshals maps
// with sorted keys and no whitespace, so this is byte-identical to the
// Python canonical for the family's inputs (the fixed ASCII subject
// constants and the gateway-validated 64-hex uid carry nothing Go's encoder
// would HTML-escape or Unicode-escape). Callers verify the sha256 of exactly
// these bytes — this helper is the one canonical renderer and must stay
// byte-parity with them.
func scopedIdentityDigestInput(uid, subject string) []byte {
	payload := map[string]any{
		"version":               1,
		"authenticated_subject": subject,
		"idempotency_uid":       uid,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		// unreachable for these value types; never mint from a bad rendering
		return nil
	}
	return b
}

// jobIDFragmentLen is the hex-fragment length of a derived job id (the
// canonical `<scope>-<64 hex>` form):64 lowercase hex characters — the
// uid-derived sha256 fragment's length and the sanctioned random suffix's.
// It is the queue's derivation constant (the pre-2026-10-29
// wire.JobIDFragmentLen lived with the deleted INV-gateway-5 jobid parser).
const jobIDFragmentLen = 64

// JobIDScope is the fixed job-id scope on every minted id (and the gateway's
// successor namespace). Because the uid alone is the identity, the scope
// segment is a stable constant, never derived from caller data (two callers
// presenting one uid must land on one row).
const JobIDScope = "async-v1"

// jobScopeName maps an opaque caller label to a job-id scope (the prepared
// mint's caller-stable prefix). A label is [A-Za-z0-9._-]-ish registry
// spelling ("service:persona-m"); a job-id scope is [a-z0-9-]+, so ':' and '.' fold
// to '-'. An empty label falls back to the fixed scope — no auth means no
// required label.
func jobScopeName(label string) string {
	if label == "" {
		return JobIDScope
	}
	return strings.ToLower(strings.NewReplacer(":", "-", ".", "-").Replace(label))
}

// randomHex returns n random lowercase hex chars. It uses crypto/rand, which is
// the sanctioned source for job-id suffixes (determinism rule, REWRITE §4.9).
func randomHex(n int) (string, error) {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b)[:n], nil
}
