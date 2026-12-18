package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// The deploy drain surface (docs/contracts/gateway.md "Queue drain";
// INV-queue-24): `mgctl deploy` holds new P2-P5 work while it waits for the
// running jobs to finish, then restarts the core, which ends the drain.
//
//	GET    /v1/queue/drain                                                -> 200 {"drain": {...}|null}
//	POST   /v1/queue/drain {"until_unix": <seconds>, "reason": "<who>"} -> 200 {"drain": {...}}
//	DELETE /v1/queue/drain                                                -> 200 {"drain": null, "released": <bool>}
//
// A refused drain is a 400 naming the queue's code (drain_reason_missing,
// drain_until_not_future, drain_past_starvation_bound, invalid_drain_request).
// Open like every route on :9090 (the 2026-10-28 ruling, INV-gateway-1).
//
// JOURNAL (observability only — no behavior, wire shape or refusal changes):
// every POST and DELETE journal-lines an ENTRY line before the queue call and
// an OUTCOME line after it, each carrying the queue call's elapsed_ms. The
// entry line is what a hang inside the queue names itself by (received, never
// returned); the outcome line names the rest — a start (with the deadline), a
// refusal (with the queue's code), an error, or a named release's released
// true/false. A freeze POST or a named DELETE that times out or fails leaves
// NO record without these lines, and the cause then stays unproven. GET stays
// line-free (the deploy tooling polls it; a line per poll is journal noise).

// drainRequest is the POST body.
type drainRequest struct {
	UntilUnix *float64 `json:"until_unix"`
	Reason    string   `json:"reason"`
	FreezeAll bool     `json:"freeze_all,omitempty"`
}

// drainView is a standing drain on the wire; null when none stands.
type drainView struct {
	SinceUnix float64 `json:"since_unix"`
	UntilUnix float64 `json:"until_unix"`
	Reason    string  `json:"reason"`
	FreezeAll bool    `json:"freeze_all,omitempty"`
}

// drainAnswer is both verbs' 200 body.
type drainAnswer struct {
	Drain    *drainView `json:"drain"`
	Released *bool      `json:"released,omitempty"`
}

func drainViewOf(st queue.DrainStatus) *drainView {
	if !st.Active {
		return nil
	}
	return &drainView{
		SinceUnix: float64(st.Since.UnixNano()) / 1e9,
		UntilUnix: float64(st.Until.UnixNano()) / 1e9,
		Reason:    st.Reason,
		FreezeAll: st.FreezeAll,
	}
}

func (s *Server) handleQueueDrain(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, drainAnswer{Drain: drainViewOf(s.queue.DrainStatus())})
		return
	case http.MethodDelete:
		// Every DELETE journal-lines entry and outcome: the entry line is
		// what a hang inside the queue names itself by (received, never
		// returned), and the outcome line names the rest — a named release
		// that found no matching freeze (released=false) and a refusal (409)
		// otherwise left no record.
		t0 := time.Now()
		reason := r.URL.Query().Get("reason")
		log.Printf("queue_drain method=DELETE reason=%q received", reason)
		released, err := s.queue.ClearDrain(reason)
		if err != nil {
			log.Printf("queue_drain method=DELETE reason=%q outcome=error error=%q elapsed_ms=%d",
				reason, err.Error(), time.Since(t0).Milliseconds())
			writeError(w, http.StatusConflict, "drain_release_failed", "drain_release_failed", err.Error())
			return
		}
		log.Printf("queue_drain method=DELETE reason=%q released=%v elapsed_ms=%d",
			reason, released, time.Since(t0).Milliseconds())
		writeJSON(w, http.StatusOK, drainAnswer{Released: &released})
		return
	}
	req, ok := decodeDrainBody(w, r)
	if !ok {
		return
	}
	secs := *req.UntilUnix
	until := time.Unix(0, int64(secs*1e9))
	start := s.queue.Drain
	if req.FreezeAll {
		start = s.queue.FreezeForDeploy
	}
	// Every POST journal-lines entry and outcome: the entry line is what a
	// hang inside the queue names itself by (received, never returned), and
	// the outcome line names the rest — a refusal or an error otherwise left
	// no record (the queue's own start line appears on success only).
	t0 := time.Now()
	log.Printf("queue_drain method=POST reason=%q freeze_all=%v until=%s received",
		req.Reason, req.FreezeAll, until.UTC().Format(time.RFC3339))
	st, err := start(until, req.Reason)
	if err != nil {
		code := "invalid_drain_request"
		for _, known := range []error{queue.ErrDrainReason, queue.ErrDrainPast, queue.ErrDrainBound, queue.ErrDrainConflict} {
			if errors.Is(err, known) {
				code = known.Error()
			}
		}
		log.Printf("queue_drain method=POST reason=%q freeze_all=%v outcome=refused code=%s elapsed_ms=%d",
			req.Reason, req.FreezeAll, code, time.Since(t0).Milliseconds())
		writeError(w, http.StatusBadRequest, "bad_request", code, err.Error())
		return
	}
	log.Printf("queue_drain method=POST reason=%q freeze_all=%v outcome=start until=%s elapsed_ms=%d",
		req.Reason, req.FreezeAll, st.Until.UTC().Format(time.RFC3339), time.Since(t0).Milliseconds())
	writeJSON(w, http.StatusOK, drainAnswer{Drain: drainViewOf(st)})
}

// decodeDrainBody reads one bounded JSON object with exactly the request's
// fields; a missing or non-finite until_unix is refused here.
func decodeDrainBody(w http.ResponseWriter, r *http.Request) (drainRequest, bool) {
	var req drainRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_drain_request", "drain body unreadable: "+err.Error())
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		msg := "drain body must be one object {until_unix, reason, optional freeze_all}"
		if err != nil {
			msg += ": " + err.Error()
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_drain_request", msg)
		return req, false
	}
	if req.UntilUnix == nil || math.IsNaN(*req.UntilUnix) || math.IsInf(*req.UntilUnix, 0) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_drain_request", "until_unix (seconds since the epoch) is required")
		return req, false
	}
	return req, true
}
