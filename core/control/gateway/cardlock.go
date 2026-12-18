package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/nextark/mg3-core/core/control/arbiter"
)

// The operator card-lock surface (docs/contracts/gateway.md "Card lock"):
// the gateway's read/set/clear door over the arbiter's standing card locks.
// The arbiter ENFORCES a lock (grant()/flipWarrants/restore); this route is
// the only surface that SETS and CLEARS one (INV-gateway-1: open like every
// route, operator ruling 2026-10-28).
//
//	GET    /v1/card/lock                          -> 200 {"locks": [<CardLockView>, ...]}
//	GET    /v1/card/lock?card=<cardID>            -> 200 {"lock": <CardLockView>|null}
//	POST   /v1/card/lock {"card","model_key","reason"} -> 200 {"lock": {...}}
//	DELETE /v1/card/lock?card=<cardID>            -> 200 {"lock": null, "released": <bool>}
//
// A refused lock is a 400 naming the card's code (missing_field, unknown_card,
// unknown_model). `card` is the EXACT governed card id (INV-arbiter-10: no
// aliasing); `model_key` the registered unit; `reason` the operator's
// <ENGINE>-LOCK word (display only, INV-config-5).

// cardLockRequest is the POST body.
type cardLockRequest struct {
	Card     string `json:"card"`
	ModelKey string `json:"model_key"`
	Reason   string `json:"reason"`
}

// cardLockAnswer is every verb's 200 body. `locks` is the all-cards read;
// `lock` the per-card read (null when none stands); `released` the DELETE's
// idempotent result (the drain's `released` semantics: an unlock of an
// unlocked card is a no-op reporting released:false).
type cardLockAnswer struct {
	Locks    *[]arbiter.CardLockView `json:"locks,omitempty"`
	Lock     *arbiter.CardLockView   `json:"lock"`
	Released *bool                   `json:"released,omitempty"`
}

func (s *Server) handleCardLock(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if card := r.URL.Query().Get("card"); card != "" {
			view := s.arb.CardLockView(card)
			if view.Card == "" {
				writeJSON(w, http.StatusOK, cardLockAnswer{})
				return
			}
			writeJSON(w, http.StatusOK, cardLockAnswer{Lock: &view})
			return
		}
		locks := s.arb.AllCardLocks()
		writeJSON(w, http.StatusOK, cardLockAnswer{Locks: &locks})
		return
	case http.MethodDelete:
		card := r.URL.Query().Get("card")
		if card == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "missing_field",
				"card (the exact governed card id) is required")
			return
		}
		if _, ok := s.reg.Card(card); !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "unknown_card",
				"unknown card "+card)
			return
		}
		_, released := s.arb.ClearCardLock(card)
		writeJSON(w, http.StatusOK, cardLockAnswer{Released: &released})
		return
	}
	req, ok := decodeCardLockBody(w, r)
	if !ok {
		return
	}
	if req.Card == "" || req.ModelKey == "" || req.Reason == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing_field",
			"card, model_key and reason are all required")
		return
	}
	if _, ok := s.reg.Card(req.Card); !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "unknown_card",
			"unknown card "+req.Card)
		return
	}
	if _, ok := s.reg.Model(req.ModelKey); !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "unknown_model",
			"unknown model "+req.ModelKey)
		return
	}
	lock := s.arb.SetCardLock(req.Card, req.ModelKey, req.Reason)
	writeJSON(w, http.StatusOK, cardLockAnswer{Lock: &lock})
}

// decodeCardLockBody reads one bounded JSON object with exactly the lock
// request's fields; an unknown field or trailing data is a refusal (the same
// one-object rule as the drain body).
func decodeCardLockBody(w http.ResponseWriter, r *http.Request) (cardLockRequest, bool) {
	var req cardLockRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_card_lock_request", "lock body unreadable: "+err.Error())
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		msg := "lock body must be one object {card, model_key, reason}"
		if err != nil {
			msg += ": " + err.Error()
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid_card_lock_request", msg)
		return req, false
	}
	return req, true
}
