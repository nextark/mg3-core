package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Ingress history normalization (INV-gateway-10).
//
// INV-gateway-10: Ephemeral thinking is never replayed; tool history always is.
// At ingress admission — before the request body is bound into the identity
// digest and before the payload is persisted or forwarded — every ASSISTANT
// history message is rebuilt to exactly role/content/tool_calls. A reasoning
// field (reasoning_content, reasoning, or any provider spelling) cannot
// survive that rebuild into a backend render, while structured tool_calls and
// the tool results that follow them ride through unchanged; response-side
// reasoning streaming is untouched (the strip is admission-side only). Owner:
// core/control/gateway.
//
// The rebuild is CLOSED (the mg3 the original's
// core/workers/worker_core/_history_messages.py assistant branch, ported): it
// keeps exactly `role`, `content` and `tool_calls`, so no spelling list of
// thinking keys is needed and none can hide from it. Two deliberate rules:
//
//   - an assistant message carrying neither content nor tool_calls is dropped
//     (an empty turn says nothing to the backend);
//   - a `tool_calls` value that is present but not a JSON array is a NAMED
//     rejection (invalid_tool_calls), never a silent drop — the original
//     silently dropped it; mg3 fails closed at the untrusted wire boundary.
//
// Non-assistant messages (user/system/tool) pass through verbatim: the
// invariant is about assistant thinking, and over-stripping would break the
// tool history agent sessions replay (the chatMessage parity rule).
//
// The normalization runs BEFORE the payload digest (marshalField), so a retry
// that differs only in its ephemeral thinking channel is the SAME identity —
// the thinking never was caller-owned payload.

// normalizeHistoryMessages rewrites the request body's `messages` value to the
// INV-gateway-10 normalized form and returns it. An absent, null or non-array
// messages value is returned unchanged (the typed decode's own named
// validation rejects it). The error names a malformed assistant tool_calls
// value (present but not a JSON array) — the caller answers the typed
// `invalid_tool_calls` rejection.
func normalizeHistoryMessages(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		// Not a JSON array: unchanged here; decodeMessages rejects it.
		return raw, nil
	}
	out := make([]json.RawMessage, 0, len(elems))
	for _, el := range elems {
		kept, err := normalizeHistoryMessage(el)
		if err != nil {
			return nil, err
		}
		if kept != nil {
			out = append(out, kept)
		}
	}
	enc, err := json.Marshal(out)
	if err != nil {
		// Every element was already valid JSON; an encode failure is a wiring
		// fault, reported as the named request-shape rejection (never a
		// silent half-normalized payload).
		return nil, fmt.Errorf("cannot encode normalized messages: %w", err)
	}
	return enc, nil
}

// normalizeHistoryMessage rebuilds one assistant history message to exactly
// role/content/tool_calls (INV-gateway-10) and returns its encoding. A
// non-assistant element is returned verbatim (kept != nil); a dropped empty
// assistant message returns nil; a malformed assistant tool_calls value
// returns the named error.
func normalizeHistoryMessage(el json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(el, &m); err != nil || m == nil {
		// Not a JSON object: verbatim (the typed decode's named validation
		// owns the rejection).
		return el, nil
	}
	var role string
	_ = json.Unmarshal(m["role"], &role)
	if !strings.EqualFold(strings.TrimSpace(role), "assistant") {
		return el, nil
	}

	out := map[string]json.RawMessage{"role": json.RawMessage(`"assistant"`)}
	if c, ok := m["content"]; ok && !isJSONEmptyContent(c) {
		out["content"] = c
	}
	tc, hasTC := m["tool_calls"]
	if hasTC && !isJSONNull(tc) {
		var arr []json.RawMessage
		if err := json.Unmarshal(tc, &arr); err != nil {
			return nil, fmt.Errorf("assistant message tool_calls must be a JSON array")
		}
		if len(arr) > 0 {
			out["tool_calls"] = tc
		}
	}
	if _, hasContent := out["content"]; !hasContent {
		if _, hasCalls := out["tool_calls"]; !hasCalls {
			// An assistant turn with neither answer nor tool request is empty:
			// dropped (the original's rule).
			return nil, nil
		}
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("cannot encode normalized assistant message: %w", err)
	}
	return enc, nil
}

// isJSONNull reports whether raw is the JSON null literal.
func isJSONNull(raw json.RawMessage) bool {
	return string(raw) == "null"
}

// isJSONEmptyContent reports whether an assistant message's content carries
// nothing to say (absent, null, or the empty string). Any other value — a
// non-empty string or a structured content array — is kept verbatim.
func isJSONEmptyContent(raw json.RawMessage) bool {
	if len(raw) == 0 || isJSONNull(raw) {
		return true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s == ""
	}
	return false
}
