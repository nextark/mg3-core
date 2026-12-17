package lifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// The slot actor's lease lifecycle over the control plane's lease HTTP API
// (POST <gateway>/api/gpu/lease — the gateway's declared lease route
// (gateway/authz.go routePolicies) and the shared wire client's documented
// path (shared/py/wire/client.py LEASE_PATH); shared/spec/lease.json governs
// the BODY shapes and names no route). The arbiter in the control process owns
// the lease decision; this client is the execution process's thin pass-through
// (the same shapes the gateway's handleLease validates: one POST per action
// with an "action" discriminator and shared/spec/lease.json's exact keys).
//
// Identity (INV-arbiter-1/4): this client carries ITS OWN process identity —
// owner_pid of the execution process on acquire, plus the explicit lease phase
// on renew. The start-ticks half of the PID + start-ticks identity is the
// kernel value the arbiter records and re-verifies (the frozen AcquireRequest
// governs no start-ticks key). A lease acquired with no recorded identity is
// dead-by-liveness on the next cycle (its renewal answers owner_unproven), so
// the pid always rides.
//
// Authentication (INV-config-7): every call carries the execution plane's
// bearer credential (Authorization: Bearer …). The credential is RUNTIME STATE
// sourced by core/cmd/mg3-execution from a state file or the environment and passed
// in here; it is never compiled in and never logged. A request with no
// credential fails before it is sent — never an unauthenticated probe at the
// subject choke point.
//
// It never invents a decision: a response it cannot map to the closed
// wire.OfferAck outcome taxonomy refuses (fail closed), and a transport
// failure reports an error — the actor's admission path answers the offer and
// the queue re-offers (INV-queue-8).

// LeaseClient is one card entry's slot.LeaseAPI over the gateway lease API.
type LeaseClient struct {
	// Gateway is the gateway HTTP door (the single ingress), e.g.
	// http://127.0.0.1:9090. Required.
	Gateway string
	// Card is the entry id the arbiter governs this card under (the registry
	// key, e.g. `card-GPU-…`). Required.
	Card string
	// Owner is this process's durable lease identity on the card: the wire
	// lease_id (shared/spec/lease.json's LeaseId pattern — one of the two
	// mints, a UUID from wire.MintLeaseID or the retired gpu-<client>-<12hex>
	// reservation mint; never a committed constant, never a bare name).
	// Required; an owner outside the mint grammar is refused before any
	// request is sent (ErrOwnerIdentity).
	Owner string
	// Credential is the bearer credential the gateway authenticates the
	// execution plane's subject with (INV-config-7). Runtime state, passed in
	// by the command; required and never printed.
	Credential string
	// TTLSeconds is the requested lease TTL (0 = 300s).
	TTLSeconds int
	// Unit is the entry's declared runtime key — the registered model key
	// this lane DEMANDS (shared/spec/lease.json's disclosed `unit`, the
	// MODEL/DEVICE axis declared at the source; the retired arbiter's
	// target_unit), named by an acquire whose job names no runtime of its own
	// (AcquireRuntime names the job's). It is the warm-adopt input at the
	// arbiter: a demand naming the card's own configured resident that is
	// loaded adopts it (nothing loads, nothing stops). Set from the entry's
	// config truth at construction; empty would mean borrower admission and is
	// not this client's case.
	Unit string
	// Discloses reports the runtimes that need a lease of their own
	// (slot.RuntimeLease: a held lease of another runtime never carries them —
	// config truth from the command; nil = none).
	Discloses func(runtimeKey string) bool
	// Client is the HTTP client (nil = a client with a 5s timeout).
	Client *http.Client
}

// defaultLeaseTTLSeconds is the requested lease TTL when none is configured.
const defaultLeaseTTLSeconds = 300

// leaseHTTPTimeout bounds one lease round trip (a hung control plane must not
// stall the actor's admission forever).
const leaseHTTPTimeout = 5 * time.Second

// leasePath is the gateway's canonical lease route (the router's declared
// POST; see the package comment).
const leasePath = "/api/gpu/lease"

// ErrOwnerIdentity is the presend identity refusal: the client's owner is not
// one of shared/spec/lease.json's two LeaseId mints (UUID v4 or the retired
// gpu-<client>-<12hex> reservation mint) — a body that cannot conform is
// never sent. errors.Is matches it from the wrapped per-call error.
var ErrOwnerIdentity = errors.New("lease client: owner identity is not one of the spec's LeaseId mints")

// Acquire offers the job to the card through the arbiter (INV-execution-1):
// accepted only with the granted lease id — an accepted answer without a lease
// id is refused (a leaseless generation is never admitted).
//
// priority is the job's ADMITTED priority (the dispatch's, INV-queue-4) and
// rides wire.LeaseAcquire unchanged: the lease boundary validates it 0-5 (the
// operator's P0 root lane included, INV-queue-3 as amended 2026-12-14) and
// never defaults, clamps or re-ranks it (a P1 job leases as P1, a P4 job as
// P4). An out-of-range priority is rejected here before any request is sent.
func (c *LeaseClient) Acquire(jobID string, priority int, payload json.RawMessage) (slot.LeaseOutcome, error) {
	return c.acquire(jobID, priority, c.Unit, payload)
}

// DisclosesRuntime implements slot.RuntimeLease.
func (c *LeaseClient) DisclosesRuntime(runtimeKey string) bool {
	return c.Discloses != nil && runtimeKey != "" && c.Discloses(runtimeKey)
}

// AcquireRuntime implements slot.RuntimeLease: the acquire naming the job's own
// runtime as the demanded unit (every job that names one, CO-18c).
func (c *LeaseClient) AcquireRuntime(jobID string, priority int, runtimeKey string, payload json.RawMessage) (slot.LeaseOutcome, error) {
	return c.acquire(jobID, priority, runtimeKey, payload)
}

func (c *LeaseClient) acquire(jobID string, priority int, unit string, payload json.RawMessage) (slot.LeaseOutcome, error) {
	body := wire.LeaseAcquire{
		Action: "acquire", Card: c.Card, Client: c.Owner,
		Priority: priority, TTLSeconds: c.ttl(),
		// INV-arbiter-1/4: this process's identity rides the acquire (the
		// arbiter records the start-ticks against it at grant and re-verifies
		// the PID + start-ticks pair every cycle).
		OwnerPID: os.Getpid(),
		JobID:    jobID,
		// The demanded runtime (the disclosed `unit` key): this lane's own
		// declared runtime key, so the arbiter can adopt the warm resident
		// instead of flipping it (target_unit parity).
		Unit: unit,
	}
	// R3 (docs/BATCH_RELEASE_PLAN.md item 4, O33): the caller's batch hint
	// rides the admitted payload (the chat body keeps its `batch` object
	// verbatim — the gateway's admission validated its shape at ingress).
	// The acquire's disclosed `batch` key (wire.LeaseAcquire.Batch) is what
	// the arbiter's more-gap consumes (Request.Batch): a `more: true` keeps
	// the model loaded for at most the card's batch_gap_secs against a
	// strictly weaker waiter. Absent/malformed here = no hint (R2 at the job
	// boundary) — the ingress already rejected a wrong shape, so a parse
	// miss here is an unknown key shape, not a dropped hint.
	if payload != nil {
		var b struct {
			Batch *wire.Batch `json:"batch"`
		}
		if err := json.Unmarshal(payload, &b); err == nil {
			body.Batch = b.Batch
		}
	}
	if err := body.Validate(); err != nil {
		return slot.LeaseOutcome{}, fmt.Errorf("lease client: %w", err)
	}
	res, err := c.call(body)
	if err != nil {
		return slot.LeaseOutcome{}, err
	}
	switch {
	case res.State == "granted":
		if res.LeaseID == "" {
			return slot.LeaseOutcome{Outcome: wire.OfferOutcomeRefused}, nil
		}
		return slot.LeaseOutcome{Outcome: wire.OfferOutcomeAccepted, LeaseID: res.LeaseID}, nil
	case res.State == "yielded", leaseTransient(res.State):
		// "yielded" is the arbiter's cooperative-yield outcome — its wire NAME
		// is the refusal table's busy row (arbiter/refusalstate.go maps it at
		// the vocabulary owner), and a mirror reporting the outcome name
		// classifies the same: the holder yields at its next job boundary, so
		// the queue re-offers later (INV-queue-8) — never a terminal refusal
		// that drops the job. Those two name a live holder (Held, CO-9); the
		// other transient states do not.
		held := res.State == "yielded" || res.State == "busy"
		out := slot.LeaseOutcome{Outcome: wire.OfferOutcomeBusy, Held: held}
		if held && res.RetryAfterSecs > 0 {
			out.RetryAfterSecs = res.RetryAfterSecs
		}
		// The refusal's substance in the arbiter's own words rides the busy
		// answer (2026-12-10, FINDINGS-card-a-flip-wedge): the queue's hold is
		// readable as WHY, not only as a cause code.
		if held {
			out.Reason = res.Reason
		}
		return out, nil
	default:
		return slot.LeaseOutcome{Outcome: wire.OfferOutcomeRefused}, nil
	}
}

// Renew renews the actor's live lease and reports whether it still holds it
// (INV-execution-2) and whether the arbiter asks it to yield (INV-execution-20:
// the renew answer's `yield` / `yield_priority`, docs/contracts/arbiter.md).
// A transport failure or an unheld lease reports Held false (the job boundary
// observes the expiry and releases). The renewal claims the active lease phase
// explicitly (INV-arbiter-1: PID + start-ticks plus an explicit phase).
func (c *LeaseClient) Renew(jobID string) slot.Renewal {
	body := wire.LeaseRenew{
		Action: "renew", LeaseID: c.Owner, TTLSeconds: c.ttl(),
		LeasePhase: "active", JobID: jobID,
	}
	if err := body.Validate(); err != nil {
		return slot.Renewal{}
	}
	res, err := c.call(body)
	if err != nil || res.State != "renewed" {
		return slot.Renewal{}
	}
	r := slot.Renewal{Held: true, Yield: res.Yield}
	if res.YieldPriority != nil {
		r.YieldPriority = *res.YieldPriority
	}
	return r
}

// Release returns the actor's lease at the job boundary (INV-execution-4). It
// is idempotent: "no lease is held to release" (the arbiter's not_ready
// answer, owner_unproven on the wire) is a successful no-op, so the actor may
// retry a failed release. The wire release addresses the lease by its identity
// alone (ReleaseRequest governs {action, lease_id} and nothing else).
func (c *LeaseClient) Release(jobID string) error {
	body := wire.LeaseRelease{Action: "release", LeaseID: c.Owner}
	if err := body.Validate(); err != nil {
		return fmt.Errorf("lease client: %w", err)
	}
	res, err := c.call(body)
	if err != nil {
		return err
	}
	switch res.State {
	case "released", "owner_unproven": // owner_unproven = nothing held: the idempotent no-op; mg3-idiom: the gateway response's state decoded at this HTTP seam (untyped external input; values frozen by lease.json) owner=lifecycle
		return nil
	default:
		return fmt.Errorf("lease release of %s on %s not completed (%s)", jobID, c.Card, res.State)
	}
}

// leaseResponse is the arbiter's decision as the gateway returns it (the
// spec's closed response shapes: state and, when granted, the lease id).
type leaseResponse struct {
	State   string `json:"state"`
	LeaseID string `json:"lease_id"`
	// Yield / YieldPriority ride the renew answer (INV-execution-20): the
	// arbiter's cooperative-yield request and the waiter's priority.
	Yield         bool `json:"yield"`
	YieldPriority *int `json:"yield_priority"`
	// RetryAfterSecs is a refusal's hint (RefusedResponse.retry_after_secs).
	RetryAfterSecs int `json:"retry_after_secs"`
	// Reason names a refusal's substance in the arbiter's own words
	// (RefusedResponse.reason, 2026-12-10 — FINDINGS-card-a-flip-wedge): the
	// queue's hold must be readable as WHY, not only as a cause code. Empty
	// when the refusal names no detail; a gateway from before it omits it.
	Reason string `json:"reason"`
}

// transientStates are the wire refusal states (shared/spec/lease.json's
// RefusalState enum — the vocabulary the lease API carries, see the mapping
// table in core/control/arbiter/refusalstate.go) that mean "not now" (the
// queue re-offers later) rather than "not this job" (the offer is answered
// refused and the chain falls through).
//
//	busy, host_ram_busy, deferred, fenced, queue_busy, holder_unproven,
//	insufficient_vram, stop_failed  -> transient (wait / retry after the hint)
//	owner_unproven, resource_mismatch, client_mismatch, anything unknown
//	                                -> refused (fail closed)
//
// (Acquire additionally classifies the arbiter's "yielded" outcome name as
// transient — see the switch there; it is an outcome, not a refusal state.)
var transientStates = map[string]bool{
	"busy":              true,
	"host_ram_busy":     true,
	"deferred":          true,
	"fenced":            true,
	"queue_busy":        true,
	"holder_unproven":   true,
	"insufficient_vram": true,
	"stop_failed":       true,
}

// leaseTransient reports whether a wire refusal state is transient.
func leaseTransient(state string) bool { return transientStates[state] }

// call posts one lease action and decodes the arbiter's decision. It fails
// before sending when the client carries no credential or an owner identity
// outside the spec's LeaseId mint grammar (never a request that cannot
// conform — the refusal is ErrOwnerIdentity).
func (c *LeaseClient) call(body any) (leaseResponse, error) {
	if c.Gateway == "" || c.Card == "" || c.Owner == "" {
		return leaseResponse{}, fmt.Errorf("lease client: gateway, card and owner are required")
	}
	if c.Credential == "" {
		return leaseResponse{}, fmt.Errorf("lease client: no bearer credential (runtime state; the lease surface authenticates every caller)")
	}
	if !wire.ValidLeaseMint(c.Owner) {
		return leaseResponse{}, fmt.Errorf("%w: %q", ErrOwnerIdentity, c.Owner)
	}
	enc, err := json.Marshal(body)
	if err != nil {
		return leaseResponse{}, fmt.Errorf("lease client: encode: %w", err)
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: leaseHTTPTimeout}
	}
	url := strings.TrimRight(c.Gateway, "/") + leasePath
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(enc))
	if err != nil {
		return leaseResponse{}, fmt.Errorf("lease client: %s: %w", url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	// INV-config-7: the bearer names this plane's registered subject; the
	// subject choke point authenticates it. The credential is never logged.
	req.Header.Set("Authorization", "Bearer "+c.Credential)
	resp, err := client.Do(req)
	if err != nil {
		return leaseResponse{}, fmt.Errorf("lease client: %s: %w", url, err)
	}
	defer resp.Body.Close()
	var res leaseResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return leaseResponse{}, fmt.Errorf("lease client: %s answered %d: %w", url, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		return leaseResponse{}, fmt.Errorf("lease client: %s answered %d (state %q)", url, resp.StatusCode, res.State)
	}
	return res, nil
}

// ttl is the requested lease TTL (defaultLeaseTTLSeconds when not configured).
func (c *LeaseClient) ttl() int {
	if c.TTLSeconds != 0 {
		return c.TTLSeconds
	}
	return defaultLeaseTTLSeconds
}

var _ slot.RuntimeLease = (*LeaseClient)(nil)
