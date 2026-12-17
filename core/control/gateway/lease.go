package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// GPU lease surface (INV-gateway-1: still only one door).
//
// Route (gap-1 decision): the canonical route is the router's declared POST
// /api/gpu/lease (authz.go routePolicies — the committed route-registry
// contract in tests/contracts/gateway pins the router to exactly the declared
// set) and the shared wire client's documented path (shared/py/wire/client.py
// LEASE_PATH). shared/spec/lease.json governs the BODY shapes and names no
// route (its keywords carry no path/URL — CONVENTIONS.md treats a schema as
// message shapes), so the decision rule's "whichever path the spec names"
// resolves to the router's own declared route (DECIDED: no /v1/leases alias
// will exist — the edge plane's persona_a client moved to this canonical route).
//
// The contract defers the lease API to this packet: one POST whose body carries
// an "action" discriminator (acquire | renew | release). The handler validates
// the body against shared/spec/lease.json's request schema for its action
// (wire.LeaseAcquire / wire.LeaseRenew / wire.LeaseRelease — the ONE Go owner
// of each body shape), maps it onto the arbiter's exported Request, and
// projects the arbiter's Result onto that schema's closed response shape. The
// arbiter is the sole owner of the lease decision; the gateway is a thin
// pass-through that owns the WIRE FORM and nothing else.
//
// Body keys are CLOSED per action (shared/spec/lease.json's request schemas are
// additionalProperties:false; wire.LeaseAcquire/Renew/Release mirror the exact
// key sets and are the one Go owner of each shape). The decode is strict:
// a body carrying any key its action does not govern — the pre-spec aliases
// `role`, `owner`, `job_cap` included — is a named 400, never a tolerated
// hint. The arbiter's role/unit lookup derives from the governed keys only.
//
// Response projection (disclosed): the arbiter's Result keeps engine detail
// (ttl_secs, refusal text, the finer decision buckets) that the closed
// response schemas govern no keys for, so the wire form carries EXACTLY the
// spec's key set per outcome — GrantedResponse | RefusedResponse for acquire,
// RenewedResponse for a successful renew, ReleasedResponse for a successful
// release, RefusedResponse for any refusal. The refusal state a caller sees is
// the spec's RefusalState vocabulary (arbiter/refusalstate.go applies the
// mapping inside Result.MarshalJSON — one vocabulary owner; this handler
// projects the already-mapped state and never re-maps it).

// leaseAction is the spec's frozen lease action vocabulary (shared/spec/
// lease.json's per-request `action` const: acquire | renew | release). The
// wire string maps onto it ONCE, at the decode boundary in handleLease; every
// switch below discriminates on the typed values, never raw strings.
type leaseAction string

const (
	leaseAcquire leaseAction = "acquire"
	leaseRenew   leaseAction = "renew"
	leaseRelease leaseAction = "release"
)

// readLeaseBody reads the request body within maxRequestBodyBytes (untrusted
// wire boundary: a body past the bound is rejected by the reader, never
// buffered whole). Every read failure, the over-bound one included, keeps the
// lease route's closed 400 shape: its deployed clients (persona_a's queue worker)
// must never see a new code.
func readLeaseBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "lease request body is unreadable")
		return nil, false
	}
	return raw, true
}

// handleLease decodes one action's CLOSED body shape (the wire type's key set
// is the schema's own — enforced with DisallowUnknownFields), validates it,
// and dispatches to the arbiter. The response is written in the spec's closed
// response shape for the action and outcome (projectLeaseResult below).
func (s *Server) handleLease(w http.ResponseWriter, r *http.Request) {
	raw, ok := readLeaseBody(w, r)
	if ok && s.serveLegacyLease(w, r, raw) {
		return
	}
	if !ok {
		return
	}
	var probe struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "lease request must be a JSON object")
		return
	}
	// The ONE string mapping onto the typed vocabulary (the leaseAction const
	// block owns the strings).
	action := leaseAction(probe.Action)
	req, ok := decodeLeaseRequest(w, raw, action)
	if !ok {
		return
	}
	res := s.callArbiter(action, req)
	body := projectLeaseResult(action, res)
	if action == leaseAcquire && body["ok"] == false {
		s.decorateWait(body, req)
	}
	writeJSON(w, http.StatusOK, body)
}

// decorateWait adds the refusal's `wait` object (RefusedResponse.wait,
// 2026-11-02): the requester's rank among the card's waiting claims, the
// holder it waits behind, the instants the arbiter's own rules would act for
// it, and the estimator's claimable-free window for the card — so an external
// caller knows where it stands instead of reading a parked lease as a stuck
// one. Absent when the requester has no recorded waiting claim.
func (s *Server) decorateWait(body map[string]any, req arbiter.Request) {
	if s.arb == nil {
		return
	}
	rep := s.arb.WaitReportFor(req.Card, req.Owner, req.Priority)
	if !rep.Found {
		return
	}
	var holder any
	if rep.Holder != nil {
		holder = map[string]any{
			"role": rep.Holder.Role, "priority": rep.Holder.Priority,
			"phase": rep.Holder.Phase, "idle_secs": rep.Holder.IdleSecs,
		}
	}
	free := queue.NewEstimator(s.queue, s.displayFacts(), queue.DefaultEstimatorParams()).CardFreeWindow(req.Card)
	var latest any
	if free.LatestKnown {
		latest = free.Latest
	}
	body["wait"] = map[string]any{
		"card":               req.Card,
		"position":           rep.Position,
		"ahead":              rep.Ahead,
		"waited_secs":        rep.WaitedSecs,
		"holder":             holder,
		"flip_in_secs":       floatOrNil(rep.FlipInSecs),
		"starvation_in_secs": floatOrNil(rep.StarvationInSecs),
		"card_free_secs":     map[string]any{"earliest": free.Earliest, "latest": latest},
	}
}

func floatOrNil(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// decodeLeaseRequest strictly decodes the body into the spec's request shape
// for its action (wire.LeaseAcquire/Renew/Release — the ONE Go owner of each
// body shape) and maps it onto the arbiter's Request. A missing action, a body
// carrying a key its schema does not govern (the pre-spec aliases `role`,
// `owner`, `job_cap` included — AcquireRequest/RenewRequest/ReleaseRequest are
// additionalProperties:false), or a body whose fields the schema rejects is a
// named 400: the wire boundary validates what the spec governs and never
// repairs or tolerates.
func decodeLeaseRequest(w http.ResponseWriter, raw []byte, action leaseAction) (arbiter.Request, bool) {
	strict := func(dst any) bool {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_lease_request",
				"lease body does not match its "+string(action)+" schema: "+err.Error())
			return false
		}
		return true
	}
	switch action {
	case leaseAcquire:
		// INV-queue-4: an acquire must carry the job's admitted priority, and
		// the boundary validates it (0-5, admission's rule — 0 = the operator's
		// P0 root lane, INV-queue-3 as amended 2026-12-14) without
		// re-deciding it — a missing or out-of-range priority is rejected,
		// never defaulted, clamped or re-ranked (that would mint priority the
		// admission never admitted).
		var body wire.LeaseAcquire
		if !strict(&body) {
			return arbiter.Request{}, false
		}
		if err := body.Validate(); err != nil {
			writeWireError(w, err)
			return arbiter.Request{}, false
		}
		// `client` is the owner identity only (it is not a model key). The
		// demanded MODEL/DEVICE identity rides the DISCLOSED optional `unit`
		// key (2026-10-29 parent decision closing the flagged spec gap) and
		// maps verbatim to Request.Unit: present names the requester's own
		// runtime lane (the warm-adopt input), absent is borrower admission
		// and is never exclusion-classed (INV-arbiter-12's own rule).
		return arbiter.Request{
			Card:       body.Card,
			Owner:      body.Client,
			Unit:       body.Unit,
			Priority:   body.Priority,
			JobID:      body.JobID,
			TTLSeconds: body.TTLSeconds,
			MinVRAMMB:  body.MinVRAMMB,
			OwnerPID:   body.OwnerPID,
			Reason:     body.Reason,
			// INV-arbiter-13: an unnamed borrower's declared host-RAM need
			// (0 = undeclared, the blanket exclusion of INV-arbiter-12).
			HostRAMBytes: body.HostRAMBytes,
			// R3 (docs/BATCH_RELEASE_PLAN.md item 4): the caller's batch hint
			// (the `batch` object, disclosed addition) rides the acquire so
			// the arbiter's more-gap can keep the model loaded for at most
			// the card's batch_gap_secs against a strictly weaker waiter.
			// ID is display/log only (never keyed on).
			Batch: batchHint(body.Batch),
		}, true
	case leaseRenew:
		// Renew/release bodies carry no priority: the arbiter reads the
		// lease's recorded one (INV-queue-4).
		var body wire.LeaseRenew
		if !strict(&body) {
			return arbiter.Request{}, false
		}
		if err := body.Validate(); err != nil {
			writeWireError(w, err)
			return arbiter.Request{}, false
		}
		return arbiter.Request{
			Owner:      body.LeaseID,
			JobID:      body.JobID,
			TTLSeconds: body.TTLSeconds,
			LeasePhase: body.LeasePhase,
		}, true
	case leaseRelease:
		var body wire.LeaseRelease
		if !strict(&body) {
			return arbiter.Request{}, false
		}
		if err := body.Validate(); err != nil {
			writeWireError(w, err)
			return arbiter.Request{}, false
		}
		return arbiter.Request{Owner: body.LeaseID}, true
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_action",
			"lease action must be acquire, renew or release")
		return arbiter.Request{}, false
	}
}

// writeWireError surfaces a wire-shape rejection as the stable 400 envelope
// with the wire error's own code as the precise rejection (INV-gateway-7).
func writeWireError(w http.ResponseWriter, err error) {
	code := "invalid_lease_request"
	msg := err.Error()
	if werr, ok := err.(*wire.WireError); ok {
		code = werr.Code
		msg = werr.Error()
	}
	writeError(w, http.StatusBadRequest, "bad_request", code, msg)
}

// callArbiter runs one arbiter decision for the action. An unknown card (or a
// body that the arbiter cannot act on) returns a named refusal bucket; the
// gateway does not invent one. Every lease decision crosses HERE exactly once,
// so this is the gateway's result→sink boundary: the arbiter's runtime
// decision record (Result.Grant) is forwarded to the transport before the
// wire projection (forwardDecision below).
func (s *Server) callArbiter(action leaseAction, req arbiter.Request) arbiter.Result {
	var res arbiter.Result
	switch action {
	case leaseAcquire, leaseRenew:
		run := func(frozen bool) {
			if frozen && (action == leaseAcquire || !s.sameExternalLeaseJob(req)) {
				res = arbiter.Result{State: "other", RetryAfter: time.Second, Refusal: &wire.Refusal{Reason: wire.RefusalUnknown, Message: "deploy freeze: new GPU work waits", At: time.Now().UTC()}}
				return
			}
			if action == leaseAcquire {
				if s.queue != nil && req.JobID != "" {
					switch job, err := s.queue.GetLight(req.JobID); {
					case err == nil && job.Status != queue.StatusQueued && job.Status != queue.StatusRunning:
						res = arbiter.Result{State: "not_ready", Refusal: &wire.Refusal{Reason: wire.RefusalUnknown, Message: "queue job has ended", At: time.Now().UTC()}}
						return
					case err == nil:
						req.QueueTurn = arbiter.QueueWaiting
						if job.Status == queue.StatusQueued && s.queue.LeaseOffer(req.JobID, req.Card) {
							req.QueueTurn = arbiter.QueueOffered
						}
					case !errors.Is(err, queue.ErrNotFound):
						res = arbiter.Result{State: "other", Refusal: &wire.Refusal{Reason: wire.RefusalUnknown, Message: "queue lease authority unreadable", At: time.Now().UTC()}}
						return
					}
				}
				if s.queue != nil && req.Unit == "" {
					req.CodingHandoffHeld = s.queue.RenderHandoffHeld(req.Card)
				}
				res = s.arb.Acquire(req)
			} else {
				res = s.arb.Renew(req)
			}
		}
		if s.queue != nil {
			s.queue.AdmissionBoundary(run)
		} else {
			run(false)
		}
	case leaseRelease:
		res = s.arb.Release(req)
	default:
		return arbiter.Result{State: "invalid_action"}
	}
	s.forwardDecision(res.Grant)
	return res
}

// A live holder may refresh its present job through the freeze, not use
// renewal to start a different job. A missing job is an ordinary heartbeat.
func (s *Server) sameExternalLeaseJob(req arbiter.Request) bool {
	if req.JobID == "" {
		return true
	}
	leases, err := s.arb.OpenLeases()
	if err != nil {
		return false
	}
	for _, lease := range leases {
		if lease.LeaseID == req.Owner && lease.ActiveJobID == req.JobID && lease.IdleSince.IsZero() {
			return true
		}
	}
	return false
}

// forwardDecision forwards one arbiter runtime decision record (the D15
// runtime.grant event's source) into the control->execution transport outbox
// (INV-arbiter-4/5 -> INV-execution-5/6). The record is Go-side decision data
// the closed lease response cannot carry (Result.Grant is json:"-"),
// so this seam is the only path by which an Acquire/Release decision can
// reach the execution plane's grant-gated start transactions. Refusals and
// recording demand mint no record and forward nothing (nil-safe: a decision
// that granted nothing is never authority).
//
// A sink error is a DELIVERY STATUS, never a lost decision: the listener's
// SendDecision retains the frame in its bounded outbox BEFORE any write (the
// reconnect's retransmit carries it with its original seq, and the grant's
// own expiry is its bound), and the retention ledger
// (StreamListener.DecisionRetention) is the observable truth of undelivered
// decisions. The lease answer — the decision itself, already durable in the
// arbiter's rows — therefore never depends on the transport's momentary
// reachability.
func (s *Server) forwardDecision(g *wire.RuntimeGrant) {
	if g == nil || s.decisionSink == nil {
		return
	}
	_ = s.decisionSink(*g)
}

// projectLeaseResult returns the arbiter's decision in shared/spec/lease.json's
// closed response shape for this action and outcome. It marshals the Result
// first (Result.MarshalJSON applies the refusal-state mapping — the one
// vocabulary owner) and reads the caller-visible state from that wire form, so
// no refusal vocabulary is duplicated here.
//
// Shapes (all keys governed; nothing extra rides):
//
//	acquire granted  -> GrantedResponse  ok/state/lease_id/stopped_units/yield_*
//	acquire refused  -> RefusedResponse  ok/state/lease_id:null/retry_after_secs
//	renew   renewed  -> RenewedResponse  state/yield/yield_*/demand_wait_secs?
//	release released -> ReleasedResponse state/restore
//	any other        -> RefusedResponse (the closed refusal shape)
func projectLeaseResult(action leaseAction, res arbiter.Result) map[string]any {
	wireState := res.State
	if b, err := json.Marshal(res); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if s, ok := m["state"].(string); ok {
				wireState = s
			}
		}
	}
	retry := int(res.RetryAfter.Seconds())
	switch {
	case action == leaseAcquire && wireState == "granted":
		return map[string]any{
			"ok": true, "state": "granted", "lease_id": res.LeaseID,
			"stopped_units":  stringOrEmpty(res.StoppedUnits),
			"yield_priority": priorityOrNil(res.YieldPriority),
			"yield_reason":   wordOrNil(res.YieldReason),
		}
	case action == leaseRenew && wireState == "renewed":
		m := map[string]any{
			"state": "renewed", "yield": res.Yielded,
			"yield_priority": priorityOrNil(res.YieldPriority),
			"yield_reason":   wordOrNil(res.YieldReason),
		}
		// demand_wait_secs rides only while a fresh demand exists (the
		// renewal reports it alongside the yield; INV-arbiter-11).
		if res.Yielded {
			m["demand_wait_secs"] = res.DemandWaitSecs
		}
		return m
	case action == leaseRelease && wireState == "released":
		// ReleasedResponse requires the disposition. The engine reports
		// "deferred"/"immediate"; a release that restored nothing (a
		// waiting-claim cancel) carries none, and `deferred` is the only
		// attested wire value (arbiter.md) — disclosed default, never a
		// silent repair of the decision.
		restore := res.Restore
		if restore == "" {
			restore = "deferred"
		}
		return map[string]any{"state": "released", "restore": restore}
	default:
		// Every refusal — and the acquire-side cooperative-yield outcome,
		// whose wire name arrives already mapped (`busy`: the refusal table's
		// "the holder yields at its next job boundary" row — arbiter/
		// refusalstate.go is the one vocabulary owner): no lease is granted
		// this call and the caller re-offers later (INV-queue-8). The busy
		// rows' "refresh by the retry hint" is honored by the engine: the
		// cooperative-yield outcome carries the card's configured
		// refusal-freshness window (refusal_fresh_secs) as its retry hint —
		// the honest zero when the card configures none.
		//
		// `reason` (2026-12-10, docs/FINDINGS-card-a-flip-wedge-20261210.md)
		// names WHY the card refused, in the arbiter's own words: a busy
		// answer used to reach the queue as a bare cause code (`lease_held`)
		// and nobody could read a wedge off the queue's own view. The
		// legacy dialect already carries exactly this (`reason` in
		// legacy_lease.go); this is the same fact on the canonical shape.
		// Absent when the decision names no refusal detail.
		body := map[string]any{
			"ok": false, "state": wireState, "lease_id": nil,
			"retry_after_secs": retry,
		}
		if res.Refusal != nil && res.Refusal.Message != "" {
			body["reason"] = res.Refusal.Message
		}
		return body
	}
}

// stringOrEmpty renders the stopped-unit list as the spec's array (empty, not
// null, when the grant stopped nothing).
func stringOrEmpty(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// priorityOrNil renders a yield priority as the spec's nullable integer (null
// when none; a present value is the admitted 1-5 the engine carries).
func priorityOrNil(p int) any {
	if p < 1 {
		return nil
	}
	return p
}

// wordOrNil renders a yield reason as the spec's nullable word (null when
// none).
func wordOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func batchHint(hint *wire.Batch) arbiter.BatchHint {
	if hint == nil {
		return arbiter.BatchHint{}
	}
	return arbiter.BatchHint{ID: hint.ID, More: hint.More}
}
