package gateway

// legacy_lease.go — the retired arbiter's lease dialect, served as-new.
//
// "Port mg3 to mg3 so it picks up and works as before": the deployed
// clients of the GPU arbiter — persona_a's queue worker
// 
// — speak the old mg3 dialect at POST /api/gpu/lease and are not ours to
// change. The the original is the retired handler
// (the kernel) and its
// public lease projection (_public() in). This adapter serves that
// exact contract at the same route and translates to the internal arbiter in
// both directions; the spec dialect (shared/spec/lease.json) keeps its closed
// shapes untouched.
//
// The old surface was loopback-trusted (no bearer) and stays that way for
// loopback callers (authz.go legacyLoopback): this box is the trust domain.
// No expiry gate exists or belongs here.
//
// Wire shapes (the original's, in full):
//
//	request  {"request_id","client","action" ∈ acquire|renew|release|status,
//	          "priority","reason","ttl_secs",
//	          "resource":{"kind","resource_key","min_vram_mb",
//	                      "release_target","purpose","device_uuid"?,
//	                      "pci_bus_id"?,...},
//	          "job":{"id","kind","priority","payload"},
//	          "lease_phase"?,"active_job_id"?,"owner_pid"?,"lease_id"?,
//	          "host_ram_bytes"? (2026-11-14, INV-arbiter-13: the declared
//	          peak host-RAM need in decimal bytes; absent = undeclared)}
//	granted  {"ok":true,"accepted":true,"state":"granted","lease_id",
//	          "client","priority","acquired_ts","expires_ts",
//	          "expires_in_secs","ttl_secs","gpu_device","device_uuid",
//	          "pci_bus_id","resource_key","model",
//	          "granted_resource":{…identity echoes…},"stopped_units"}
//	renewed  the same lease facts (new expiry), "state":"renewed".
//	refused  {"ok":false,"accepted":false,"state","reason","held_by",
//	          "held_priority","retry_after_secs","your_priority",
//	          "lease_id":null}
//	          `state` is the retired arbiter's vocabulary (arbiter.WireState:
//	          busy, queue_busy, host_ram_busy, insufficient_vram, deferred,
//	          fenced, holder_unproven, owner_unproven, stop_failed,
//	          resource_mismatch; `other` for an internal error). For
//	          host_ram_busy, held_by/held_priority name the live exclusion
//	          lease (its runtime key), on whichever card it sits.
//	release  may carry "next":{"lease_id","priority","job":{"id"}} — the
//	          releaser's next job for this card (2026-11-11, a disclosed
//	          addition). The answer then carries "next_recorded": bool and,
//	          when false, "next_error": next_malformed | next_lease_id_invalid
//	          | next_priority_invalid | next_card_unknown |
//	          next_claim_withdrawn | next_not_durable. The release itself is
//	          answered as without it.
//	status   {"leased","client","lease_id","priority","acquired_ts",
//	          "expires_ts","expires_in_secs","ttl_secs","gpu_device",
//	          "device_uuid","pci_bus_id","resource_key","model"}
//
// The timing contract is mg3's exactly (/):
// DEFAULT_TTL_SECS=1800 when a request names none, clamped to
// max(30, min(7200)) by the arbiter bounds (cards.json min/max_ttl_secs).
// acquired_ts/expires_ts are epoch floats; every persona_a reader keys on them
// (, the comfy mg3_arbiter node, and the launcher's lease proofs), so every lease-bearing response carries them.
//
// Lease handles keep the old mint (gpu-<client>-<12hex>) and key the internal
// row; that also dissolves the old one-row-per-client collision when one
// client holds two cards at once.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/wire"
)

// legacyDefaultTTL is the old arbiter's DEFAULT_TTL_SECS (the original source),
// MG3_GPU_ARBITER_DEFAULT_TTL): the lease life when a request names none.
const legacyDefaultTTL = 1800

// legacyClientDefaultPriority is the old CLIENT_DEFAULT_PRIORITY
// (the original source): the lease priority a priority-less request gets per
// client, falling back to DEFAULT_PRIORITY=5 (the original source). This is the
// per-persona default ladder — nothing more.
func legacyClientDefaultPriority(client string) int {
	switch client {
	case "persona-c":
		return 3
	case "persona-m", "persona_a", "background":
		return 5
	default:
		return 5
	}
}

// legacyLeaseRequest is the old dialect's body (see the file header).
type legacyLeaseRequest struct {
	RequestID   string          `json:"request_id"`
	Client      string          `json:"client"`
	Action      string          `json:"action"`
	Priority    int             `json:"priority"`
	Reason      string          `json:"reason"`
	TTLSeconds  int             `json:"ttl_secs"`
	LeasePhase  string          `json:"lease_phase"`
	ActiveJobID string          `json:"active_job_id"`
	OwnerPID    int             `json:"owner_pid"`
	LeaseID     string          `json:"lease_id"`
	ResourceKey string          `json:"resource_key"`
	DeviceUUID  string          `json:"device_uuid"`
	PCIBusID    string          `json:"pci_bus_id"`
	FlatModel   string          `json:"model"`
	Resource    json.RawMessage `json:"resource"`
	Job         json.RawMessage `json:"job"`
	// Next is the release's optional "my next job for this card is this"
	// (2026-11-11, a disclosed addition the retired dialect never had):
	// {"lease_id","priority","job":{"id"}}. See legacyNext.
	Next json.RawMessage `json:"next"`
	// HostRAMBytes is the borrower's declared peak host-RAM need in decimal
	// bytes (2026-11-14, a disclosed addition, INV-arbiter-13): anon peak plus
	// margin. Absent or 0 = undeclared (INV-arbiter-12's blanket exclusion);
	// negative is refused. Read on acquire; a lease keeps the figure it was
	// granted with.
	HostRAMBytes int64 `json:"host_ram_bytes"`
}

// legacyJobID reads a job block's id in either JSON form, a number (the
// acquire's `job.id`) or a string (the release's `next.job.id`), as the one
// string the arbiter keys claims and leases by. "" when the block carries
// none or is unreadable (partial identity is tolerated, as everywhere here).
func legacyJobID(job json.RawMessage) string {
	var block struct {
		ID json.RawMessage `json:"id"`
	}
	if len(job) == 0 || json.Unmarshal(job, &block) != nil || len(block.ID) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(block.ID, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(block.ID, &n) == nil {
		return n.String()
	}
	return ""
}

// legacyNext decodes a release's `next` block. ok is false for anything that
// is not an object carrying a lease id (the arbiter then validates the id's
// mint and the priority, and names what is wrong): a release never fails
// because of it. A named-but-priority-less `next` stays readable with a
// sentinel priority the arbiter refuses by name (next_priority_invalid) — a
// missing priority is never a defaulted band: since the 2026-12-14 P0 root
// lane a declared 0 IS a valid band, so an absent key must not read as one.
func legacyNext(raw json.RawMessage) (arbiter.NextClaim, bool) {
	var next struct {
		LeaseID  string          `json:"lease_id"`
		Priority *int            `json:"priority"`
		Job      json.RawMessage `json:"job"`
	}
	if json.Unmarshal(raw, &next) != nil || next.LeaseID == "" {
		return arbiter.NextClaim{}, false
	}
	prio := -1 // sentinel: a named `next` without a priority names its own gap
	if next.Priority != nil {
		prio = *next.Priority
	}
	return arbiter.NextClaim{Owner: next.LeaseID, Priority: prio, JobID: legacyJobID(next.Job)}, true
}

// nextMalformed is the release answer's `next_error` for a `next` the route
// could not read; the arbiter names the others (arbiter.Next*).
const nextMalformed = "next_malformed"

// legacyResource is the identity block of the old dialect.
type legacyResource struct {
	Kind        string `json:"kind"`
	ResourceKey string `json:"resource_key"`
	MinVRAMMB   int    `json:"min_vram_mb"`
	DeviceUUID  string `json:"device_uuid"`
	PCIBusID    string `json:"pci_bus_id"`
	Model       string `json:"model"`
}

// isLegacyLeaseBody reports whether raw speaks the old dialect: the resource
// block is its hallmark, and the spec dialect never carries one (its key set
// is closed — `card` names the target there).
func isLegacyLeaseBody(raw []byte) bool {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil {
		return false
	}
	_, hasResource := probe["resource"]
	_, hasCard := probe["card"]
	_, hasResourceKey := probe["resource_key"]
	return !hasCard && (hasResource || hasResourceKey)
}

// serveLegacyLease handles one old-dialect call end to end. It reports false
// when the body is not the old dialect (the spec decode then owns it).
func (s *Server) serveLegacyLease(w http.ResponseWriter, r *http.Request, raw []byte) bool {
	if !isLegacyLeaseBody(raw) {
		return false
	}
	var req legacyLeaseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeLegacyError(w, "bad_request", "legacy lease body is unreadable")
		return true
	}
	var res legacyResource
	if len(req.Resource) > 0 {
		_ = json.Unmarshal(req.Resource, &res) // partial identity is tolerated: the original echoes what it gets
	}
	// The old handler read identity from the resource block OR flat at the top
	// level (gpuctl's require_lease_proof sends the flat form). Merge the same
	// fields exactly as it did.
	if res.DeviceUUID == "" && res.ResourceKey == "" {
		res.ResourceKey, res.DeviceUUID, res.PCIBusID, res.Model =
			req.ResourceKey, req.DeviceUUID, req.PCIBusID, req.FlatModel
	}
	card := legacyCardKey(res)
	switch req.Action {
	case "status":
		s.legacyLeaseStatus(w, card, req, res)
	case "acquire", "renew", "release":
		s.legacyLeaseAction(w, card, req, res)
	default:
		log.Printf("legacy_lease action=%s card=%s client=%s outcome=refused reason=unsupported_action",
			req.Action, card, req.Client)
		writeLegacyError(w, "bad_request", "unsupported gpu lease action: "+req.Action)
	}
	return true
}

// legacyCardKey resolves the old resource identity onto a registry card key.
// The device UUID is the immutable identity both sides carry; the old
// resource_key names alone (persona_a-primary/…) are persona_a's own vocabulary and
// resolve only with a UUID. A request without one is refused named — never
// guessed onto a card.
func legacyCardKey(res legacyResource) string {
	if res.DeviceUUID != "" {
		if strings.HasPrefix(res.DeviceUUID, "card-") {
			return res.DeviceUUID
		}
		return "card-" + res.DeviceUUID
	}
	return ""
}

// legacyHandle mints one lease handle in the old format
// (gpu-<client>-<12hex> — the original's reservation mint) and returns the
// owner key the internal row is filed under.
func legacyHandle(client string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "gpu-" + client + "-" + hex.EncodeToString(b[:])
}

// legacyHolderClient derives the holder's OWN identity for the response echo.
// A legacy-minted handle (gpu-<client>-<12hex>) carries its client verbatim
// (the client part may itself contain dashes — only the trailing 12-hex mint
// is stripped); a spec-dialect handle (an opaque owner id) falls back to the
// lease row's recorded role. The REQUESTER's self-name is never used as the
// holder label (2026-10-30: echoing req.Client made a foreign card-b-q4 holder
// read as "persona_a" and misled the caller's conservative stale-lease check).
func legacyHolderClient(handle, role string) string {
	if client := wire.LeaseMintClient(handle); client != "" {
		return client // the mint's one reader (the arbiter's "same requester" asks it too)
	}
	return role
}

// epochSecs is the original's timestamp form: a float Unix epoch
// (_public() builds acquired_ts/expires_ts this way; every reader parses
// them as float seconds).
func epochSecs(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// legacyLeaseFacts is the original's _public() projection: the lease fields
// every old reader consumes, flattened at the response's top level.
func legacyLeaseFacts(res legacyResource, handle, client string, prio, ttl int, acquired, expires time.Time) map[string]any {
	return map[string]any{
		"lease_id":        handle,
		"client":          client,
		"priority":        prio,
		"acquired_ts":     epochSecs(acquired),
		"expires_ts":      epochSecs(expires),
		"expires_in_secs": max(0, int(expires.Sub(time.Now()).Seconds())),
		"ttl_secs":        ttl,
		"resource_key":    res.ResourceKey,
		"device_uuid":     res.DeviceUUID,
		"gpu_device":      res.DeviceUUID,
		"pci_bus_id":      res.PCIBusID,
		"model":           res.Model,
	}
}

// legacyLeaseAction runs one acquire/renew/release through the arbiter
// (callArbiter is the one decision→sink seam) and projects the Result onto
// the old response shapes.
func (s *Server) legacyLeaseAction(w http.ResponseWriter, card string, req legacyLeaseRequest, res legacyResource) {
	if card == "" {
		log.Printf("legacy_lease action=%s card=%s client=%s outcome=refused reason=no_device_uuid",
			req.Action, card, req.Client)
		writeLegacyError(w, "bad_request", "resource identity required (device_uuid)")
		return
	}
	prio := req.Priority
	if prio <= 0 {
		prio = legacyClientDefaultPriority(req.Client)
	}
	ttl := req.TTLSeconds
	if ttl <= 0 {
		ttl = legacyDefaultTTL
	}
	jobID := req.ActiveJobID
	if jobID == "" {
		jobID = legacyJobID(req.Job)
	}
	if req.HostRAMBytes < 0 {
		log.Printf("legacy_lease action=%s card=%s client=%s outcome=refused reason=host_ram_bytes_negative",
			req.Action, card, req.Client)
		writeLegacyError(w, "bad_request", "host_ram_bytes must be a positive byte count when present")
		return
	}
	owner := req.LeaseID
	if owner == "" && req.Action == "acquire" {
		owner = legacyHandle(req.Client)
	}
	arbReq := arbiter.Request{
		Card:       card,
		Owner:      owner,
		Priority:   prio,
		TTLSeconds: ttl,
		MinVRAMMB:  res.MinVRAMMB,
		OwnerPID:   req.OwnerPID,
		JobID:      jobID,
		// INV-arbiter-13: the borrower's declared need rides its acquire.
		HostRAMBytes: req.HostRAMBytes,
	}
	var action leaseAction
	switch req.Action {
	case "acquire":
		action = leaseAcquire
	case "renew":
		action = leaseRenew
	case "release":
		action = leaseRelease
	}
	if action == leaseRelease && len(req.Next) > 0 {
		writeJSON(w, http.StatusOK, s.legacyReleaseWithNext(arbReq, req, res, card, owner, ttl, prio))
		return
	}
	out := s.callArbiter(action, arbReq)
	// The action journal-lines the arbiter's answer (the runtime.grant decision
	// record crosses the seam separately; this line is the LEGACY client's view
	// of it, for the readback comparison the lease-visibility audit owed):
	// granted names the minted handle, refused names the wire state.
	log.Printf("legacy_lease action=%s card=%s client=%s outcome=%s lease_id=%s",
		req.Action, card, req.Client, arbiter.WireState(out.State), out.LeaseID)
	body := s.legacyProject(out, req, res, card, owner, ttl, prio)
	writeJSON(w, http.StatusOK, body)
}

// legacyReleaseWithNext is a release that names the releaser's next job for
// the card ("I am releasing, and my next job for this card is this"): the
// arbiter releases and records that job's waiting claim in one decision, so
// the requester's batch stays visible across the gap between its two leases
// (arbiter/releasenext.go). The answer is the ordinary release answer plus
// `next_recorded`, and `next_error` naming why not. A release never fails
// because of its `next`.
func (s *Server) legacyReleaseWithNext(arbReq arbiter.Request, req legacyLeaseRequest, res legacyResource, card, owner string, ttl, prio int) map[string]any {
	next, readable := legacyNext(req.Next)
	var out arbiter.Result
	nextErr := nextMalformed
	if readable {
		out, nextErr = s.arb.ReleaseWithNext(arbReq, next)
		s.forwardDecision(out.Grant) // the same result->sink seam as callArbiter
	} else {
		out = s.callArbiter(leaseRelease, arbReq)
	}
	log.Printf("legacy_lease action=release card=%s client=%s outcome=%s lease_id=%s next_recorded=%v",
		card, req.Client, arbiter.WireState(out.State), out.LeaseID, nextErr == "")
	body := s.legacyProject(out, req, res, card, owner, ttl, prio)
	body["next_recorded"] = nextErr == ""
	if nextErr != "" {
		body["next_error"] = nextErr
	}
	return body
}

// legacyLeaseStatus answers the old read: is a lease live on this resource for
// this client (persona_a's external_lease_live / _primary_lease_status_live gate).
// The projection is the original's _public() flattened shape — the launcher's
// proof and the comfy mg3_arbiter node key on acquired_ts/ttl_secs and
// expires_ts and will not accept a lease without them.
func (s *Server) legacyLeaseStatus(w http.ResponseWriter, card string, req legacyLeaseRequest, res legacyResource) {
	leased := false
	handle := ""
	remaining := 0
	prio := req.Priority
	role := ""
	client := ""
	if card != "" {
		if id, rem, p, r, ok := s.arb.LegacyLease(card); ok {
			leased, handle, remaining, prio, role = true, id, int(rem.Seconds()), p, r
			client = legacyHolderClient(handle, role)
			if client == "" && s.render != nil {
				client = s.render.LeaseExecutor(card, handle) // a render-lane claim is its executor's
			}
		}
	}
	// The readback journal-lines the answer: whether the legacy status read saw
	// the card's lease, and to whom — the readback-vs-canonical comparison the
	// lease-visibility audit owed. The render lane's own lines (naming entry and
	// lease) are the other half of the comparison, already journaled.
	log.Printf("legacy_lease action=status card=%s client=%s leased=%v lease_id=%s owner=%s prio=%d remaining_s=%d",
		card, req.Client, leased, handle, client, prio, remaining)
	if !leased {
		writeJSON(w, http.StatusOK, map[string]any{
			"leased":       false,
			"client":       req.Client,
			"lease_id":     "",
			"resource_key": res.ResourceKey,
			"gpu_device":   res.DeviceUUID,
			"state":        "free",
			"ok":           true,
		})
		return
	}
	expires := time.Now().Add(time.Duration(remaining) * time.Second)
	body := legacyLeaseFacts(res, handle, client, prio, remaining, expires.Add(-time.Duration(remaining)*time.Second), expires)
	body["leased"] = true
	body["state"] = "leased"
	body["ok"] = true
	writeJSON(w, http.StatusOK, body)
}

// legacyProject maps one arbiter Result onto the old response shapes: the
// granted form carries the identity echoes the client verifies
// (lease_grant_matches_resource) and the _public() lease facts; the refused
// form carries the demand facts (held_by / held_priority / the instructed
// retry) its waiting loop reads.
func (s *Server) legacyProject(out arbiter.Result, req legacyLeaseRequest, res legacyResource, card, owner string, ttl, prio int) map[string]any {
	// The state is the wire vocabulary's, never the engine's internal bucket:
	// the retired arbiter said `busy`, `queue_busy`, `host_ram_busy`, ... and
	// those are the words its clients branch on. Until 2026-11-11 this route
	// sent the buckets as they were: `host_lock` (the retired arbiter's `host_ram_busy`) and `priority_low` (its `busy`)
	// fell into the client's unknown-state fallback, a 300 s park that was
	// exactly the claim's life.
	//
	// The the original's renew carries the cooperative-yield SIGNAL to the holder
	// (renew: {"ok":true,"state":"renewed","yield":...}) — a
	// yielded RENEW is a successful renew the holder honors at its job
	// boundary, never a refusal. Only the waiter-side yield reads busy
	// (WireState maps that outcome too). (2026-10-29 audit item 10: rewriting
	// yielded renewals to ok:false here deadlocked the turn-taking — the P2
	// holder never yielded, the P1 wait never ended.)
	state := arbiter.WireState(out.State)
	identity := map[string]any{
		"resource_key": res.ResourceKey,
		"device_uuid":  res.DeviceUUID,
		"pci_bus_id":   res.PCIBusID,
		"model":        res.Model,
	}
	now := time.Now()
	if state == "granted" {
		body := legacyLeaseFacts(res, out.LeaseID, req.Client, prio, ttl, now, now.Add(time.Duration(ttl)*time.Second))
		body["ok"] = true
		body["accepted"] = true
		body["state"] = "granted"
		body["granted_resource"] = identity
		body["stopped_units"] = out.StoppedUnits
		return body
	}
	if state == "released" || state == "renewed" {
		body := legacyLeaseFacts(res, owner, req.Client, prio, ttl, now, now.Add(time.Duration(ttl)*time.Second))
		body["ok"] = true
		body["accepted"] = true
		body["state"] = state
		body["restore"] = out.Restore
		if out.Yielded {
			// The the original's renew yield signal (renew): the holder
			// yields at its job boundary for the more-urgent waiter.
			body["yield"] = true
			if out.DemandWaitSecs > 0 {
				body["demand_wait_secs"] = out.DemandWaitSecs
			}
		}
		return body
	}
	retry := int(out.RetryAfter.Seconds())
	if retry < 0 {
		retry = 0
	}
	// The old shape names the holder ("held_by") and its priority: read them
	// from the card's live lease (the old arbiter's held_by was the holder's
	// client; the handle encodes it).
	heldBy, heldPrio := "", 0
	if h, _, p, role, ok := s.arb.LegacyLease(card); ok {
		heldBy, heldPrio = legacyHolderClient(h, role), p
	}
	// A host-RAM refusal is caused by the exclusion's holder, which may sit
	// on the OTHER card: name that lease (its runtime and priority), not the
	// requested card's. With no live excluded lease behind the refusal
	// (unproven admission) the card's own facts stand.
	if state == "host_ram_busy" {
		if runtime, p, ok := s.arb.HostLockLease(); ok {
			heldBy, heldPrio = runtime, p
		}
	}
	reason := state
	if out.Refusal != nil && out.Refusal.Message != "" {
		reason = out.Refusal.Message
	}
	return map[string]any{
		"ok": false, "accepted": false, "state": state, "lease_id": nil,
		"reason": reason, "held_by": heldBy, "held_priority": heldPrio,
		"retry_after_secs": retry, "your_priority": prio,
	}
}

// writeLegacyError writes one named legacy refusal (the old surface answered
// 200 with a body the client's tolerant reader classified; the strict
// variants are carried as ok:false so a waiting loop never spins on an HTTP
// error it cannot classify).
func writeLegacyError(w http.ResponseWriter, code, message string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": false, "accepted": false, "state": code, "reason": message, "lease_id": nil,
	})
}

// legacyLoopback reports whether the peer is loopback (the old surface's
// trust domain). Both address forms are checked: the literal and the mapped
// v4/v6 forms.
func legacyLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
