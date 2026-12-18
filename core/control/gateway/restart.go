package gateway

// The config-driven resident restart route: POST /v1/runtime/restart — the
// operator's own sanctioned door for a resident restart. The body names
// {entry, unit, epoch}; the demand crosses the one control<->execution channel as
// the disclosed runtime.restart event and the correlated restart.result answers it
// (the lifecycle family's shape, extended with the epoch).
//
// The verb is a CODE-CONTROLLED RESTART on the execution plane (Manager.Restart):
// drain at the job boundary, restore the card's CONFIGURED resident (the registry's
// identity — INV-config-5), NEVER a release of the interactive hold. The arbiter
// does NOT gate the verb (the ruling); it is TOLD through its bounded restart
// record — the window is minted HERE, at the demand arrival, BEFORE the demand is
// forwarded (the arbiter knows before the plane starts, so the window is closed
// around the whole actuation). The window's model is resolved from the registry HERE
// (the route is the one place that knows the unit it announced); a caller that
// cannot resolve the model is refused by name (a window with no model could not
// answer the same-model question).
//
// The route reads the CORRELATED result (the drain proof `restored` or the named
// refusal) through the stream listener's restart sink, bounded (restartResultBound):
// a silent plane reads the submission receipt (pending), never a fake restored. The
// arbiter's window clears at the correlated result (the PRIMARY clear — the unit is
// back), the TTL backstop or a positive peer-model report (the arbiter's own record,
// core/control/arbiter/restart.go).

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// restartResultBound bounds the route's wait for the execution plane's
// Manager.Restart CORRELATED result (the drain proof or the named refusal). It is
// the verb's own drain bound (lifecycle restartDrainBound, 200 s) plus the stream's
// delivery margin: a silent plane reads the submission receipt (pending), never a
// fake restored. The bound also ends at the request's context (the caller's
// disconnect never leaves a parked waiter).
const restartResultBound = 210 * time.Second

// restartRequest is the route's body: the demand's {entry, unit, epoch}.
type restartRequest struct {
	// Entry is the opaque config entry id (the card) the restart names.
	Entry string `json:"entry"`
	// Unit is the resident unit the restart names (mg3-*.service).
	Unit string `json:"unit"`
	// Epoch is the restart epoch (idempotency marker for at-least-once redelivery;
	// echoed by the correlated result).
	Epoch int64 `json:"epoch"`
}

// handleRestart serves POST /v1/runtime/restart: the config-driven resident restart
// demand for one card's resident unit. The demand is validated (entry + unit
// grammar, positive epoch), the arbiter's restart window is minted (the model
// resolved from the registry), the demand crosses the stream as runtime.restart, and
// the route reads the correlated restart.result — `restored` or the named refusal —
// bounded. An unwired or refusing seam answers fail-closed 503 (never a fake restored).
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req restartRequest
	if !decodeRestartBody(w, r, &req) {
		return
	}
	// The wire demand's own validation (entry + unit required, positive epoch): a
	// malformed demand is refused by name before any seam call.
	demand := wire.RuntimeRestart{Entry: req.Entry, Unit: req.Unit, Epoch: req.Epoch}
	if err := demand.Validate(); err != nil {
		writeRestartReceipt(w, http.StatusBadRequest, restartReceipt{
			State: "blocked", Code: "invalid_runtime_restart", Detail: err.Error()})
		return
	}
	// The unit grammar is the lifecycle boundary's (checkRestartUnitGrammar —
	// mg3-*.service, no shell metacharacters). The route re-checks it here so a
	// malformed unit is refused by name BEFORE the window is minted and the demand
	// crosses (the arbiter never guesses a unit's model).
	if !validRestartUnit(req.Unit) {
		writeRestartReceipt(w, http.StatusBadRequest, restartReceipt{
			State: "blocked", Code: "invalid_runtime_restart",
			Detail: "unit " + req.Unit + " is not a plain mg3-*.service name"})
		return
	}
	// Resolve the unit's model from the registry (the route is the one place that
	// knows the unit it announced): the arbiter's window carries it so the gate
	// answers a same-model demand against it. A unit no model names is refused by
	// name (a window with no model could not answer the question).
	model, ok := s.modelForUnit(req.Unit)
	if !ok {
		writeRestartReceipt(w, http.StatusNotFound, restartReceipt{
			State: "blocked", Code: "unknown_unit",
			Detail: "no registered model names the unit " + req.Unit})
		return
	}
	// The card must be governed (the entry is the card the resident runs on).
	if _, ok := s.reg.Card(req.Entry); !ok {
		writeRestartReceipt(w, http.StatusNotFound, restartReceipt{
			State: "blocked", Code: "unknown_card",
			Detail: "entry " + req.Entry + " is not a governed card"})
		return
	}
	// MINT the arbiter's restart window at the demand arrival, BEFORE the demand is
	// forwarded: the arbiter knows before the plane starts, so the window is closed
	// around the whole actuation (the stop, the drain and the restore). The mint
	// disarms the card's resident flag (the armed flag may not outlive the actuation
	// it describes) and journals the window.
	s.arb.NoteRestartDemand(req.Entry, req.Unit, model, req.Epoch, s.clock.Now())
	if s.restartSink == nil {
		writeRestartReceipt(w, http.StatusServiceUnavailable, restartReceipt{
			State: "pending", Code: "restart_seam_unwired", Entry: req.Entry, Unit: req.Unit})
		return
	}
	if err := s.restartSink(demand); err != nil {
		writeRestartReceipt(w, http.StatusServiceUnavailable, restartReceipt{
			State: "pending", Code: "restart_refused", Entry: req.Entry, Unit: req.Unit,
			Detail: err.Error()})
		return
	}
	// The demand is delivered. The drain proof is the execution plane's
	// Manager.Restart's CORRELATED result — the gateway names the transition, it
	// never invents the proof. The route reads the correlated result (the drain proof
	// `restored` or the named refusal) bounded; a silent plane reads the submission
	// receipt (pending), never a fake restored.
	if rl, ok := s.restartResults(); ok {
		bound := make(chan struct{})
		go func() {
			select {
			case <-r.Context().Done():
			case <-time.After(restartResultBound):
			}
			close(bound)
		}()
		if res, ok := rl.AwaitRestartResult(req.Entry, req.Unit, bound); ok {
			if res.OK {
				writeRestartReceipt(w, http.StatusOK, restartReceipt{
					State: "restored", Entry: req.Entry, Unit: req.Unit, Epoch: res.Epoch})
			} else {
				writeRestartReceipt(w, http.StatusOK, restartReceipt{
					State: "blocked", Code: res.Reason, Entry: req.Entry, Unit: req.Unit,
					Epoch: res.Epoch, Detail: res.Detail})
			}
			return
		}
	}
	writeRestartReceipt(w, http.StatusOK, restartReceipt{
		State: "restarting", Entry: req.Entry, Unit: req.Unit, Epoch: req.Epoch})
}

// restartReceipt is the route's receipt — the lifecycle family's receipt shape
// (state/code/entry/unit), extended with the demand's epoch and the refusal's
// detail. States are the closed {restarting, restored, blocked, pending}; `code`
// names a refusal or a wait reason.
type restartReceipt struct {
	State  string `json:"state"`
	Code   string `json:"code,omitempty"`
	Entry  string `json:"entry,omitempty"`
	Unit   string `json:"unit,omitempty"`
	Epoch  int64  `json:"epoch,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// writeRestartReceipt writes one restart receipt at the given status.
func writeRestartReceipt(w http.ResponseWriter, status int, rec restartReceipt) {
	writeJSON(w, status, rec)
}

// decodeRestartBody reads the route's {entry, unit, epoch} body. A malformed body
// (not a JSON object, or a missing/zero field) is refused by name — the demand is
// never silently ignored.
func decodeRestartBody(w http.ResponseWriter, r *http.Request, req *restartRequest) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // hard cap; the body is small
	var body map[string]json.RawMessage
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil || body == nil || len(body) == 0 || dec.More() {
		writeRestartReceipt(w, http.StatusBadRequest, restartReceipt{
			State: "blocked", Code: "invalid_runtime_restart",
			Detail: "body must be a JSON object naming {entry, unit, epoch}"})
		return false
	}
	var raw restartRequest
	if err := json.Unmarshal(mustJSON(body), &raw); err != nil {
		writeRestartReceipt(w, http.StatusBadRequest, restartReceipt{
			State: "blocked", Code: "invalid_runtime_restart", Detail: err.Error()})
		return false
	}
	*req = raw
	return true
}

// validRestartUnit re-checks the lifecycle boundary's unit grammar (the appctl
// helper's closed mg3-*.service shape — the unit.go decodeManagedUnit rule): a plain
// name, no shell metacharacters. The wire stays config-free; the grammar is the
// lifecycle boundary's, re-checked here so a malformed unit is refused by name
// BEFORE the window is minted.
func validRestartUnit(unit string) bool {
	return strings.HasPrefix(unit, "mg3-") && strings.HasSuffix(unit, ".service") &&
		!strings.ContainsAny(unit, " \t\n\r/;|&$`\\\"'")
}

// modelForUnit resolves the model a managed unit runs (the registry's own identity
// — INV-config-5): the route is the one place that knows the unit it announced, so
// the arbiter's window carries the resolved model. A unit no model names reads ""
// (the route refuses by name — a window with no model could not answer the
// same-model question).
func (s *Server) modelForUnit(unit string) (string, bool) {
	for key, u := range s.reg.ManagedUnits() {
		if u != nil && u.Name == unit {
			return key, true
		}
	}
	return "", false
}
