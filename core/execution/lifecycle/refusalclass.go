package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// Refusal classification at the backend error decode (INV-execution-15) and
// the typed readiness observation (INV-execution-16). Hostram.go sibling
// pattern: pure classification beside the decode owner — this package is
// where the backend's error answer and the readiness probe are decoded
// (complete.go / remote.go / probe.go); the typed vocabulary and the
// run-failure mapping have one owner, core/execution/slot.
//
// INV-execution-15: a deterministic capacity/context refusal (prompt+
// reservation >= the model's context contract — the registry `context` fact,
// as measured by the backend's own tokenizer; re-measuring cannot admit the
// generation) is classified HARD and terminalizes immediately as the typed
// `context_length_exceeded` job.error with its fixed public message, zero
// retries, for every request kind. Everything undecoded stays TRANSIENT (the
// safe typed fallback) and retries only under the queue's existing bounded
// backoff (INV-queue-8). An unknown code is never free text and never minted
// deterministic.
//
// INV-execution-16: a readiness observation that could not be COMPLETED is
// PENDING — momentarily unobservable metadata, neither an eligibility
// verdict nor a refusal. It is decided here (the probe is the observation
// source) and consumed by the slot actor's brief hold-and-re-observe.

// contextLengthBackendCodes is the closed set of structured backend error
// identifiers (the OpenAI/llama `error.code` / `error.type` fields) that
// prove a measured capacity overflow. Identifiers only — the backend's
// message text is never sniffed (no phrase rule exists anywhere here).
var contextLengthBackendCodes = map[string]bool{
	"context_length_exceeded":   true,
	"exceed_context_size_error": true,
}

// capacityRefusalStatuses are the HTTP statuses a deterministic capacity/
// context refusal answers with (the OpenAI/llama shape).
var capacityRefusalStatuses = map[int]bool{400: true, 413: true}

// DecodeBackendFailure classifies one decoded backend error answer into the
// typed run failure (INV-execution-15). Pure: the raw answer in, the closed
// vocabulary out.
//
//   - a capacity refusal (status 400/413 and a structured `error.code`/
//     `error.type` from the closed allowlist) -> HARD `context_length_exceeded`
//     carrying the FIXED public message — the backend's body is never
//     propagated on a hard code (sanitized boundary);
//   - anything else -> TRANSIENT `run_failed` (the safe typed fallback)
//     naming the status and the truncated body, the existing debug shape.
func DecodeBackendFailure(status int, body []byte) *slot.RunError {
	if capacityRefusalStatuses[status] {
		var decoded struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(body, &decoded); err == nil && decoded.Error != nil {
			identifiers := map[string]bool{}
			for _, key := range []string{"code", "type"} {
				if value, ok := decoded.Error[key].(string); ok {
					identifiers[strings.ToLower(strings.TrimSpace(value))] = true
				}
			}
			for identifier := range identifiers {
				if contextLengthBackendCodes[identifier] {
					return slot.NewRunError(slot.ClassHard, wire.CodeContextLength,
						slot.PublicMessage(wire.CodeContextLength))
				}
			}
		}
	}
	return slot.NewRunError(slot.ClassTransient, slot.RunFailedCode,
		fmt.Sprintf("backend answered %d: %s", status, truncate(string(body), 256)))
}

// DecodeStreamFailure classifies an in-band error event of a streamed
// completion (INV-execution-15): the backend answered 200, began the stream
// and then reported that the turn failed (`data: {"error":{...}}` — an excluded runtime's
// EngineDied/EngineSilent, llama-server's mid-stream error). Admission was
// already past, so it is never the hard capacity refusal: TRANSIENT
// `run_failed` carrying the backend's own reason (its `error.message`, else
// the raw object), truncated like DecodeBackendFailure's body.
func DecodeStreamFailure(errObj json.RawMessage) *slot.RunError {
	reason := string(errObj)
	var decoded struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(errObj, &decoded) == nil && decoded.Message != "" {
		reason = decoded.Message
	}
	return slot.NewRunError(slot.ClassTransient, slot.RunFailedCode,
		"backend ended the stream with an error: "+truncate(reason, 256))
}

// ObservationOf classifies one readiness observation (INV-execution-16).
// Pure: (ready, probe error) in, the closed observation state out.
//
//   - no error: ready / not-ready is what the probe OBSERVED;
//   - an error that is the observation failing to complete (probe timeout or
//     a cancelled window) -> PENDING: the readiness metadata is momentarily
//     unobservable — that is neither an eligibility verdict nor a refusal;
//   - any other error (connection refused, DNS — an OBSERVED absence of a
//     backend) -> NOT_READY: transient, answered busy and re-offered under
//     the queue's existing bounded backoff (INV-queue-8).
func ObservationOf(ready bool, err error) slot.ReadinessState {
	if err == nil {
		if ready {
			return slot.ReadinessReady
		}
		return slot.ReadinessNotReady
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		(errors.As(err, &netErr) && netErr.Timeout()) {
		return slot.ReadinessPending
	}
	return slot.ReadinessNotReady
}

// ObserveReadiness is the Backend's typed readiness observation (INV-
// execution-16): the same probe and state bookkeeping as Readiness, except a
// PENDING observation never records the backend as not-ready (an unobservable
// moment is not an observation of absence). A resident that is still LOADING
// (started, never yet reported ready, child not stopped) is PENDING: its
// readiness metadata is momentarily unobservable (the INV-16 definition) —
// the load is in flight under the granted lease and the actor's hold rides it
// out. An OBSERVED absence (a stopped/dead child) and a ready-then-failing
// backend stay not-ready (their own registered rules).
func (b *Backend) ObserveReadiness(ctx context.Context) slot.ReadinessState {
	probe := b.m.probeFor(b.spec)
	res, err := probe.Probe(ctx)
	if authErr, ok := IsAuthFailure(err); ok {
		b.emitAuthFailure(authErr)
	}
	state := ObservationOf(err == nil && res.Ready(b.spec.Advertised), err)
	if state == slot.ReadinessPending {
		return state
	}
	if state == slot.ReadinessNotReady && b.readyAt.IsZero() && !b.stopped {
		return slot.ReadinessPending
	}
	ready := state == slot.ReadinessReady
	b.mu.Lock()
	was := b.ready
	b.ready = ready
	if ready && b.readyAt.IsZero() {
		b.readyAt = time.Now()
	}
	b.mu.Unlock()
	if ready != was {
		b.emit()
	}
	return state
}

// ObserveReadiness is the RemoteSlot's typed readiness observation
// (INV-execution-16): the endpoint probe's observation, classified by
// ObservationOf.
func (r *RemoteSlot) ObserveReadiness(ctx context.Context) slot.ReadinessState {
	res, err := r.probe.Probe(ctx)
	return ObservationOf(err == nil && res.ReadySlot(r.slot), err)
}

// compile-time checks: both clients report the typed observation.
var _ slot.ReadinessObserver = (*Backend)(nil)
var _ slot.ReadinessObserver = (*RemoteSlot)(nil)
