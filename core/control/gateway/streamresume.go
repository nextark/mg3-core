package gateway

// The coder-stream identity and resume vocabulary — the 2026-10-31 port of
// the original's idempotent stream recovery (core/gateway/idempotent_async.py
// coder_payload / coder_stream_job_id / coder_successor_job_id /
// coder_stream_interrupted + queue_stream.py's resume flow). A transport
// retry of an OpenCode turn must adopt the SAME durable job, and a job that
// lost its work to a stream disconnect must resume under a successor
// identity — never mint a second generation for one turn.
//
// Port notes (the original is the semantic source):
//   - identity = the request payload minus routing/id/job_id (advisory
//     routing must not re-mint) and minus native_session_id (a hint added
//     later must not remint either) — coder_stream_job_id's exact shape,
//     canonical JSON, hashed to the 64-hex uid form INV-queue-1 adopts on.
//     Byte-for-byte Python parity is NOT required: both hashes are computed
//     on this side of the wire; determinism per payload is the contract.
//   - the resume identity is sha256(uid + ":resume") (coder_successor_job_id).
//   - an INTERRUPTED terminal is one that lost its work: cancelled with
//     reason `stream_client_disconnected` (the ESC law's own constant). The
//     the original's other half (`error` + failure_code `worker_restarted`) has no
//     mg3 spelling yet: an executor restart here releases the claim and the
//     queue's re-offer RE-RUNS the job (same outcome, different mechanism).
//     When a distinct worker-restarted failure code lands, it joins the
//     predicate here (queue_stream.py:128's first clause).
//   - a deliberate cancel is never interrupted: a user ESC stays cancelled.
//   - the resume runs ONLY when nothing was published yet ("a native
//     continuation owns partial-output recovery" — queue_stream.py:143): a
//     restarted generation must never be appended to a published prefix.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// latencyClassInteractiveCoder is the request class the identity applies to
// (the original's coder_payload gate: `_latency_class` + `session_id`).
const latencyClassInteractiveCoder = "interactive_coder"

// identityDroppedKeys are excluded from the identity payload: advisory
// routing/ids never re-mint a generation, and the native session hint must
// not either (coder_payload + coder_stream_job_id).
var identityDroppedKeys = map[string]bool{
	"routing": true, "id": true, "job_id": true, "native_session_id": true,
}

// TurnUID returns the 64-hex identity uid of a chat turn body: the
// deterministic payload identity (the original's coder_stream_job_id). Every
// uid-less turn gets one — a byte-identical transport retry adopts the same
// durable job (INV-queue-1). ok=false only for a body that is not a JSON
// object (those keep the non-idempotent path).
func TurnUID(body []byte) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "", false
	}
	// SCOPE (reverted 2026-11-01 after the persona_a incident: the generalized
	// form collapsed persona_a's INTENTIONAL identical submits — its
	// video_prompt_rewrite lane posts identical bodies as separate jobs —
	// into adopted rows (`prepared_expired`/`not_found` on its video
	// pipeline). Payload identity applies only to the interactive-coder
	// class the original gated it on; every other caller keeps one-job-per-
	// submit semantics. Widening this needs the caller-class seam, not the
	// body shape.
	if m["_latency_class"] != latencyClassInteractiveCoder {
		return "", false
	}
	sid, _ := m["session_id"].(string)
	if sid == "" {
		return "", false
	}
	identity := make(map[string]any, len(m))
	for k, v := range m {
		if !identityDroppedKeys[k] {
			identity[k] = v
		}
	}
	// json.Marshal sorts map keys: the canonical form (the original uses
	// sort_keys=True with compact separators).
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

// SuccessorUID is the resume identity of an interrupted coder stream: the
// the original's coder_successor_job_id in uid form.
func SuccessorUID(uid string) string {
	sum := sha256.Sum256([]byte(uid + ":resume"))
	return hex.EncodeToString(sum[:])
}

// InterruptedCoderTerminal reports whether a terminal state lost its work to
// a stream disconnect (the port's mapping of coder_stream_interrupted — see
// the port notes above for the worker-restarted clause's mechanism).
// reason is the cancellation reason recorded on the terminal.
func InterruptedCoderTerminal(status, reason string) bool {
	return status == "cancelled" && reason == cancelReasonClientGone
}

// ResumableGeneration is the resume decision over a durable generation (the
// the original's queue_stream.py:128-132 branch): the interruption was recorded
// (state interrupted — the disconnect-cancel class), execution ownership is
// released, NOTHING was published (a native continuation owns partial-output
// recovery), and a deterministic successor exists. The successor re-admit is
// idempotent: the successor uid ADOPTS on repeat (INV-queue-1), so retries
// never mint a second generation of work.
func ResumableGeneration(state string, released bool, publishedPrefix, successorID string) bool {
	return state == "interrupted" && released && publishedPrefix == "" && successorID != ""
}
