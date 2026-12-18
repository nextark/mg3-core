package lifecycle

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// Complete runs one admitted job against the backend's /v1/chat/completions
// endpoint (the real OpenAI/llama-server shape) and parses the completion
// (slot.ParseCompletion — INV-execution-11). A transport failure or a
// non-200 response is a failed run: it reports a ClientResult whose Err is
// set, which the actor's boundary maps to job.error (INV-execution-5). It
// never invents a result.
//
// entry is the chain-entry id of the dispatched offer (slot.ExecutionClient):
// the generation's telemetry join key, recorded verbatim as the record's card
// identity (Timings.Card) — `card-GPU-…` for a local card, `remote-<name>` for
// a remote slot, never a raw GPU UUID and never absent (INV-execution-13 /
// INV-queue-16).
//
// INV-execution-13 (the E1 telemetry seam): the response body's
// `usage`/`timings` block is extracted into ClientResult.Timings by
// ExtractTimings (timings.go), composed with the generation's own facts (the
// backend's runtime key and chain-entry id, the request/response clock bounds,
// and the observed load/residency — never values invented here). A body that
// reports no usable measurement leaves Timings nil: the completion is accepted
// and recorded as the unknown record.
func (b *Backend) Complete(ctx context.Context, jobID string, payload json.RawMessage, entry string) (slot.ClientResult, error) {
	return b.CompleteStream(ctx, jobID, payload, entry, nil)
}

// CompleteStream runs the generation with live token deltas (the retired
// queue_stream's live chunks): the backend is asked for a STREAMING response
// and each delta is handed to onDelta as it arrives; the final result body is
// synthesized from the accumulated stream so ParseCompletion/ExtractTimings
// see the same contract shape as the non-streaming path.
func (b *Backend) CompleteStream(ctx context.Context, jobID string, payload json.RawMessage, entry string, onDelta func(string)) (slot.ClientResult, error) {
	if ok, incidentID := b.beginCompletionID(); !ok {
		return slot.ClientResult{}, slot.RunErrorf(slot.ClassTransient,
			wire.CodeRunFailed, "backend is stopped or an arbiter stop is in progress", incidentID)
	}
	defer b.serving.Add(-1)
	started := time.Now()
	// ADMISSION DISCIPLINE (the original's context contract: CONTEXT_LENGTH_ERROR_CODE + its fixed public message): a prompt that
	// exceeds the model's window is refused HERE with the named
	// `context_length_exceeded` hard failure — never a backend round trip
	// that dies mid-run and leaves the caller's turn cancelled (the
	// 2026-10-31 run_failed class on big-file turns). The estimate is the
	// core's one estimator (wire.EstimatePromptTokens), the same the queue's
	// chain-walk fit gate reads (INV-queue-15), so a job the queue offers
	// here was already measured the same way.
	if mdl, hasModel := b.m.reg.Model(b.ModelKey); hasModel && mdl.Context() > 0 {
		if est := wire.EstimatePromptTokens(payload); est > mdl.Context() {
			return slot.ClientResult{}, slot.NewRunError(slot.ClassHard,
				wire.CodeContextLength, slot.PublicMessage(wire.CodeContextLength))
		}
	}
	// LIVE DELIVERY: with a delta sink attached (a streaming caller waits at
	// the gateway) the backend is asked to STREAM and every delta object is
	// forwarded as it arrives (the retired queue_stream's partial deltas);
	// the stored run is synthesized from the same accumulation — content,
	// reasoning_content and tool_calls (fragments merged by index), finish
	// reason and usage — so the retained completion and the live stream can
	// never disagree (the 2026-10-31 accumulator dropped tool_calls and the
	// layer was switched off; it carries them now). Without a sink the body
	// passes through verbatim (stream=false, set at admission).
	wireBody := b.withManagedSession(ctx, jobID, b.withServedModel(payload))
	if onDelta != nil {
		wireBody = withStreaming(wireBody)
	}
	url := chatURL(b.spec.Endpoint)
	keyFile := ""
	if b.spec.Endpoint != nil {
		keyFile = b.spec.Endpoint.APIKeyFile
	}
	// SAFETY NET (completionTimeout): a bounded HTTP client UNDER the ctx
	// contract — the ctx above stays the PRIMARY bound (the client cancel and
	// the job wall-clock deadline, INV-execution-14); this client timeout
	// only bounds the call a DETACHED ctx would leave unbounded (the audit
	// lane-c-esc-interrupt.md failure class). Complete and CompleteStream
	// share this single path.
	bound := b.completionTimeout()
	// TRANSPORT RETRY (the restart-transient class): a completion that fails
	// at the TRANSPORT layer — EOF, connection refused/reset, no response — is
	// racing a backend restart, not failing its job (live 2026-11-02: one
	// planned mg3-llm-*-q6 restart turned healthy runs into run_failed
	// "completion of <job> … : EOF"). The retry is paced by the backend's own
	// readiness observation, never a sleep constant: after a transport
	// failure the endpoint is re-observed at the configured observation hold
	// (queue.observation_hold_secs — INV-execution-16's re-observation
	// cadence) until it reads READY, then the call is made again; a transport
	// failure against an endpoint that already observes READY is a real
	// failure and is returned. A RESPONSE with a status is authoritative and
	// never retried; a cancelled ctx (the caller gone, O25) returns at once;
	// the wall-clock bound caps the whole exchange.
	deadline := time.Now().Add(bound)
	hold := time.Duration(b.m.reg.ObservationHoldSeconds()) * time.Second
	var resp *http.Response
	var err error
	for {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBody))
		if rerr != nil {
			return slot.ClientResult{}, fmt.Errorf("lifecycle: completion request for %s: %w", jobID, rerr)
		}
		req.Header.Set("Content-Type", "application/json")
		if aerr := setBackendAuth(req, keyFile, b.ModelKey); aerr != nil {
			return slot.ClientResult{}, aerr
		}
		resp, err = (&http.Client{Timeout: time.Until(deadline)}).Do(req)
		if err == nil {
			break
		}
		if !b.awaitRestart(ctx, deadline, hold) {
			return slot.ClientResult{}, completionFailure(ctx,
				fmt.Sprintf("lifecycle: completion of %s at %s", jobID, url), bound, err)
		}
	}
	defer resp.Body.Close()
	// The delta path applies ONLY to a real SSE response: the request is
	// passed through verbatim (tool_calls preserved), so a JSON body must
	// never be scanned for "data:" lines (that produced empty results).
	streaming := onDelta != nil && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	var body []byte
	if !streaming {
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxCompletionBytes))
		if err != nil {
			return slot.ClientResult{}, completionFailure(ctx,
				fmt.Sprintf("lifecycle: completion body of %s", jobID), bound, err)
		}
	}
	if authStatus(resp.StatusCode) {
		// The backend refused the credential: the NAMED class (auth.go),
		// surfaced to the job boundary as job.error — never swallowed into a
		// generic failure or an empty result.
		return slot.ClientResult{}, authFailed(b.ModelKey, "completion of %s: backend answered %d", jobID, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		// INV-execution-15: the backend error is decoded and classified here
		// (the decode owner) — a hard capacity refusal becomes the typed
		// `context_length_exceeded` failure (fixed public message, zero
		// retries at the run boundary); anything else is the transient safe
		// fallback. The wrapper keeps the job context for logs and the typed
		// failure unwraps through it (errors.As).
		return slot.ClientResult{}, fmt.Errorf("lifecycle: completion of %s: %w",
			jobID, DecodeBackendFailure(resp.StatusCode, body))
	}
	if !streaming {
		res := slot.ParseCompletion(body)
		res.Timings = ExtractTimings(body, b.generationFacts(started, time.Now(), entry))
		return res, nil
	}
	// Streaming path: parse the SSE lines OFF THE LIVE SOCKET as they arrive
	// (reading the body first would buffer the whole generation and deliver
	// every delta at the end — the exact latency this exists to remove).
	acc := streamAccum{}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1<<16), 1<<22)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		acc.feed(data, onDelta)
	}
	// A mid-stream read failure (the client safety bound firing on a wedged
	// stream, a reset connection) is an ERROR — never a silently truncated or
	// empty synthesized result passing as success (a timeout must not end in
	// a silent empty success).
	if err := scanner.Err(); err != nil {
		return slot.ClientResult{}, completionFailure(ctx,
			fmt.Sprintf("lifecycle: completion stream of %s", jobID), bound, err)
	}
	// An in-band error event (the backend's answer to a turn that failed
	// after its 200 — an excluded runtime's EngineDied/EngineSilent, llama-server's
	// mid-stream error) is the run's failure, decoded with the backend's own
	// reason (INV-execution-15) — never dropped so that the empty
	// accumulation reads as a finished turn (2026-11-14, excluded_runtime-deepseek).
	if acc.failure != nil {
		return slot.ClientResult{}, fmt.Errorf("lifecycle: completion stream of %s: %w",
			jobID, DecodeStreamFailure(acc.failure))
	}
	syn := acc.synthesize()
	res := slot.ParseCompletion(syn)
	res.Timings = ExtractTimings(syn, b.generationFacts(started, time.Now(), entry))
	return res, nil
}

// withStreaming asks the backend for an SSE stream whose final chunk carries
// usage (OpenAI stream_options.include_usage) — the body is otherwise the
// admitted payload verbatim. A body that is not a JSON object passes through
// (the backend answers it by name).
func withStreaming(payload json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return payload
	}
	obj["stream"] = json.RawMessage("true")
	obj["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return out
}

// streamAccum accumulates a llama-server SSE stream into the contract body:
// the OpenAI chunk shape in (delta.content / delta.reasoning_content /
// delta.tool_calls fragments addressed by index), the chat.completion body
// out. Every non-empty delta object is forwarded verbatim to onDelta.
type streamAccum struct {
	content, reasoning, finish string
	toolCalls                  []toolCallAccum
	head                       map[string]json.RawMessage // id/object/created/model… from the first chunk
	usage, timings             json.RawMessage
	failure                    json.RawMessage // the first in-band `error` object: the turn failed
}

// toolCallAccum is one streamed tool call (fragments concatenate by index).
type toolCallAccum struct {
	id, typ, name, args string
}

type streamDelta struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"`
	ToolCalls        []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (a *streamAccum) feed(data []byte, onDelta func(string)) {
	var ch struct {
		Choices []struct {
			Delta        json.RawMessage `json:"delta"`
			FinishReason string          `json:"finish_reason"`
		} `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
		Timings json.RawMessage `json:"timings"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &ch); err != nil {
		return
	}
	if len(ch.Error) > 0 && string(ch.Error) != "null" && a.failure == nil {
		a.failure = ch.Error
	}
	if a.head == nil {
		var head map[string]json.RawMessage
		if json.Unmarshal(data, &head) == nil {
			a.head = head
		}
	}
	if len(ch.Usage) > 0 && string(ch.Usage) != "null" {
		a.usage = ch.Usage
	}
	if len(ch.Timings) > 0 && string(ch.Timings) != "null" {
		a.timings = ch.Timings
	}
	if len(ch.Choices) == 0 {
		return
	}
	c := ch.Choices[0]
	if c.FinishReason != "" {
		a.finish = c.FinishReason
	}
	var d streamDelta
	if len(c.Delta) == 0 || json.Unmarshal(c.Delta, &d) != nil {
		return
	}
	a.content += d.Content
	a.reasoning += d.ReasoningContent
	for _, tc := range d.ToolCalls {
		for len(a.toolCalls) <= tc.Index {
			a.toolCalls = append(a.toolCalls, toolCallAccum{})
		}
		acc := &a.toolCalls[tc.Index]
		if tc.ID != "" {
			acc.id = tc.ID
		}
		if tc.Type != "" {
			acc.typ = tc.Type
		}
		acc.name += tc.Function.Name
		acc.args += tc.Function.Arguments
	}
	if d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) > 0 {
		onDelta(string(c.Delta))
	}
}

func (a *streamAccum) synthesize() []byte {
	out := map[string]any{}
	for _, k := range []string{"id", "object", "created", "model", "system_fingerprint"} {
		if v, ok := a.head[k]; ok {
			out[k] = v
		}
	}
	out["object"] = "chat.completion"
	if len(a.usage) > 0 {
		out["usage"] = a.usage
	}
	if len(a.timings) > 0 {
		out["timings"] = a.timings
	}
	msg := map[string]any{"role": "assistant", "content": a.content}
	if a.reasoning != "" {
		msg["reasoning_content"] = a.reasoning
	}
	if len(a.toolCalls) > 0 {
		calls := make([]map[string]any, 0, len(a.toolCalls))
		for _, tc := range a.toolCalls {
			typ := tc.typ
			if typ == "" {
				typ = "function"
			}
			calls = append(calls, map[string]any{
				"id": tc.id, "type": typ,
				"function": map[string]any{"name": tc.name, "arguments": tc.args},
			})
		}
		msg["tool_calls"] = calls
	}
	out["choices"] = []map[string]any{{"index": 0, "message": msg, "finish_reason": a.finish}}
	js, _ := json.Marshal(out)
	return js
}

// generationFacts assembles the generation's own capture-time facts (INV-
// execution-13). The first generation a backend child serves follows its
// load/switch (no prompt cache could have been resident at its start); later
// generations run on the resident backend. LoadMs is the observed
// spawn -> first-positive-readiness cost of that load (0 when unmeasured).
// The card identity is the dispatched chain-entry id (the join key), not the
// raw card UUID.
func (b *Backend) generationFacts(started, finished time.Time, entry string) GenerationFacts {
	b.mu.Lock()
	res := ResidencyResident
	if b.gens == 0 {
		res = ResidencyFreshLoad
	}
	b.gens++
	loadMs := 0.0
	if !b.spawnedAt.IsZero() && !b.readyAt.IsZero() && b.readyAt.After(b.spawnedAt) {
		loadMs = float64(b.readyAt.Sub(b.spawnedAt)) / float64(time.Millisecond)
	}
	b.mu.Unlock()
	return GenerationFacts{
		Model:      b.ModelKey,
		Card:       entry,
		StartedAt:  float64(started.UnixNano()) / float64(time.Second),
		FinishedAt: float64(finished.UnixNano()) / float64(time.Second),
		Residency:  res,
		LoadMs:     loadMs,
	}
}

// Release is the job boundary's drain (INV-execution-5's warm residency —
// the seam's rule in slot/execution.go): a proven no-op that never unloads
// the resident. The model stays loaded between jobs; a stop is the arbiter's
// flip decision actuated through the Manager's Stop (or the plane's
// shutdown), never the job boundary.
func (b *Backend) Release() (slot.DrainProof, error) {
	return slot.DrainProof{Proven: true}, nil
}

// maxCompletionBytes bounds one completion body read (a backend that streams
// unbounded output must not exhaust the execution process).
const maxCompletionBytes = 64 << 20

// completionTimeout is the completion call's client-timeout SAFETY NET
// (audit lane-c-esc-interrupt.md). The run's ctx remains the PRIMARY bound: it
// carries the client cancel and the job wall-clock deadline (INV-execution-14)
// and is what normally aborts a generation. This timeout only bounds the call
// a DETACHED ctx would leave unbounded (a wedged response read, a lost
// deadline) — a safety net only, never a contract change.
//
// The value derives from the job wall clock (INV-config-13's
// queue.job_wall_clock_seconds, read through its one named reader
// Registry.JobWallClockSeconds — INV-config-6): the request starts strictly
// AFTER the run's wall-clock anchor, so a client timeout of exactly the
// wall-clock bound can never fire before the wall clock would — it only
// catches what the wall clock already lost. A DISABLED wall clock (0) has no
// expiry to stay behind, so the net falls back to the conservative constant
// below and the call is still never left unbounded.
// awaitRestart decides whether a transport failure is worth one more call:
// it re-observes the backend's readiness (the probe's own bounded round trip
// plus the configured hold between observations) until the endpoint reads
// READY again — true, retry — or the ctx/deadline ends — false. An endpoint
// that already reads READY at the FIRST observation was never restarting:
// the failure was real and is returned (false), so retries never inflate.
// A backend that cannot come back by itself (comingBack) ends the wait at
// once: the failure stands, the run ends and the card is free.
func (b *Backend) awaitRestart(ctx context.Context, deadline time.Time, hold time.Duration) bool {
	if b.m.probeFor == nil {
		return false // no readiness observer wired: the failure stands
	}
	first := true
	for {
		if ctx.Err() != nil || !time.Now().Before(deadline) || !b.comingBack(ctx) {
			return false
		}
		probeCtx, cancel := context.WithDeadline(ctx, deadline)
		state := b.ObserveReadiness(probeCtx)
		cancel()
		if state == slot.ReadinessReady {
			return !first
		}
		first = false
		select {
		case <-ctx.Done():
			return false
		case <-time.After(hold):
		}
	}
}

// comingBack reports whether a backend that stopped answering can answer
// again without anybody starting it: it was not ordered to stop, and its unit
// is active (the engine is loading) or activating (systemd is restarting it).
// A unit that reads inactive or failed is restarted by nobody — Restart=no
// (the an excluded runtime profiles), or a start limit — and waiting for it held the run,
// its lease and the card until the job wall clock, an hour (2026-12-01). An
// unreadable state is not a dead unit: the wait goes on. A backend with no
// unit (a remote endpoint) is as before.
func (b *Backend) comingBack(ctx context.Context) bool {
	b.mu.Lock()
	stopped, unit := b.stopped, b.unit
	b.mu.Unlock()
	if stopped {
		return false
	}
	if unit == "" || b.m.unitControl == nil {
		return true
	}
	probeCtx, cancel := context.WithTimeout(ctx, unitAliveProbe)
	defer cancel()
	if us, ok := b.m.unitControl.(UnitState); ok {
		state, err := us.State(probeCtx, unit)
		return err != nil || (state != "inactive" && state != "failed")
	}
	active, err := b.m.unitControl.IsActive(probeCtx, unit)
	return err != nil || active
}

func (b *Backend) completionTimeout() time.Duration {
	if secs := b.m.reg.JobWallClockSeconds(); secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return completionTimeoutFloor
}

// completionTimeoutFloor is the safety net's conservative constant for a
// DISABLED job wall clock (see completionTimeout): 3600s — the operator's own
// wall-clock value (MG3_JOB_WALL_CLOCK_SECS anti-wedge, operator-set
// 2026-10-21), keeping the wall-clock relationship even in the fallback.
const completionTimeoutFloor = 3600 * time.Second

// completionFailure renders one completion transport failure in the caller's
// existing error shape: a plain wrapped error whose chain survives — the run
// boundary's RunErrorOf types it the transient run_failed and the message
// rides job.error (never a panic, never a silent empty success). When the
// CLIENT safety bound fired while the request ctx was still live (the wedged
// call a detached ctx cannot bound), the message names the bound so job.error
// is legible; a ctx abort (the client cancel or the wall-clock expiry — typed
// by the actor itself) keeps the pre-existing message shape.
func completionFailure(ctx context.Context, prefix string, bound time.Duration, err error) error {
	if ctx.Err() == nil && timeoutErr(err) {
		return fmt.Errorf("%s: timed out at the %s client safety bound (the request ctx was live; ctx cancellation remains the primary bound): %w",
			prefix, bound, err)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// timeoutErr reports whether err carries a fired time bound (the client
// safety timeout, a net deadline, or a deadline-exceeded ctx).
func timeoutErr(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// chatURL renders the backend's chat-completions endpoint from its launch
// spec (the loopback host/port INV-config-9 validated).
func chatURL(l *config.Endpoint) string {
	if l == nil {
		return ""
	}
	return "http://" + net.JoinHostPort(l.Host, strconv.Itoa(l.Port)) + "/v1/chat/completions"
}

// truncate shortens s to n bytes for an error message (never a full body).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
