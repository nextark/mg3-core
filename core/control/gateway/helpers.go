package gateway

import (
	"encoding/json"
	"net/http"
	"time"
)

// Clock is the small injected time source the gateway needs for streaming
// replay timestamps. It is a narrow interface so tests can drive a deterministic
// clock and the hot path never sleeps on real time. The wall clock is created
// here and injected where timing matters.
type Clock interface {
	// Now returns the current wall-clock time.
	Now() time.Time
	// Since returns the duration elapsed since t (t in the past).
	Since(t time.Time) time.Duration
}

// realClock is the production clock: it delegates to time.
type realClock struct{}

// Now implements Clock.
func (realClock) Now() time.Time { return time.Now() }

// Since implements Clock.
func (realClock) Since(t time.Time) time.Duration { return time.Since(t) }

// --- JSON field extraction helpers -----------------------------------------
// These read one field out of an already-decoded JSON object. They are the
// typed boundary conversion: a decoded wire value becomes a typed value before
// any state write (REWRITE §3.3 / hardening §4.3).

func stringField(obj map[string]json.RawMessage, key string) string {
	raw, ok := obj[key]
	if !ok {
		return ""
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func boolField(obj map[string]json.RawMessage, key string) bool {
	raw, ok := obj[key]
	if !ok {
		return false
	}
	var b bool
	_ = json.Unmarshal(raw, &b)
	return b
}

func intPtrField(obj map[string]json.RawMessage, key string) *int {
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	var n int
	_ = json.Unmarshal(raw, &n)
	return &n
}

// declaredPriority reads the declared priority proposal from a decoded JSON
// body with the two-key lookup the prepared surface pioneered: the primary
// key first, the legacy key second (`priority`, else legacy `queue_priority`).
// A present-but-non-integer value is a named request-shape rejection (400),
// never a silent zero; a present integer is passed through AS-IS (its 0-5
// range is the queue's admission rule, the INV-gateway-7 rejection — declared
// 0 is the operator's P0 root lane, admitted only from a root-lane persona).
// Absent on both keys = no declaration -> the persona's default rules.
func declaredPriority(w http.ResponseWriter, obj map[string]json.RawMessage) (*int, bool) {
	for _, key := range []string{"priority", "queue_priority"} {
		raw, ok := obj[key]
		if !ok || string(raw) == "null" {
			continue
		}
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid_priority",
				key+" must be an integer")
			return nil, false
		}
		return &n, true
	}
	return nil, true
}

// isUID reports whether s is a 64-hex idempotency uid (the wire contract's
// `idempotency_uid` shape: 64 hex when present).
func isUID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// metaUIDField reads `meta.idempotency_uid` — the reference wire location of
// the idempotency uid (idempotent_async.py idempotency_uid_from_body: that is
// where the clients write it). A body with no `meta` object or no
// `meta.idempotency_uid` key yields "" (absent). A PRESENT value that is not
// a JSON string (including null) is the named request-shape rejection
// (400 `invalid_idempotency_uid`), never a silent absent; the 64-hex shape is
// validated at admission (the contract: 64 hex when present).
func metaUIDField(w http.ResponseWriter, obj map[string]json.RawMessage) (string, bool) {
	raw, ok := obj["meta"]
	if !ok {
		return "", true
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
		return "", true // not a JSON object: no meta uid (the reference's rule)
	}
	uidRaw, has := meta["idempotency_uid"]
	if !has {
		return "", true
	}
	var uid string
	if err := json.Unmarshal(uidRaw, &uid); err != nil || isJSONNull(uidRaw) {
		writeError(w, http.StatusBadRequest, "bad_request", upstreamInvalidUID,
			"idempotency_uid must be 64 hex")
		return "", false
	}
	return uid, true
}

func decodeMessages(raw json.RawMessage) []chatMessage {
	if len(raw) == 0 {
		return nil
	}
	var msgs []chatMessage
	_ = json.Unmarshal(raw, &msgs)
	return msgs
}

// marshalField returns the full decoded body re-encoded as raw JSON, so the
// gateway can bind the exact payload bytes into the Persona-m-family identity
// digest. An absent body yields empty (deterministic digest of empty).
func marshalField(obj map[string]json.RawMessage) []byte {
	b, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	return b
}
