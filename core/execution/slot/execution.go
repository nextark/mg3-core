// Package slot implements the per-card (and per-remote-slot) serial slot actor
// (INV-execution-1). A slot admits one generation at a time (INV-execution-7),
// renews its lease throughout inference and checks expiry only at the job
// boundary (INV-execution-2), observes cancellation as peer-EOF of the exact
// job (INV-execution-3), and builds the INV-execution-11 completion signal —
// an accepted, error-free, QUIESCENT tool_calls continuation opportunity —
// only after its quiescence proof for that job (INV-execution-4).
//
// A remote slot (a frozen endpoint host:port from config, no local GPU lease —
// INV-execution-9) is a first-class slot with the same serial actor: the same
// serial states, the same job boundary, and no lease API at all.
//
// The actor runs the admitted job through its ExecutionClient (one goroutine
// per admitted generation; the result flows back through the actor's own
// completion event) and answers offers, cancellations and boundaries through
// the observation seams supplied at construction. It imports no control-plane
// package: the seams are function values, so the actor owns only its own card
// or remote endpoint (INV-execution-7). Its state machine is a synchronous
// method (step) so it is testable without timing; Run() pumps the inbound
// channels into step.
//
// Model selection (INV-execution-8) is the Selector seam, decided in exactly
// one place (the actor's stepOffer). Two clauses:
//
//   - CHAIN-ENTRY CLAUSE: when the queue dispatches a job to a named entry
//     (chain targeting, INV-queue-15) and that entry DECLARES the runtime it
//     serves (a remote slot's registered `model` binding, INV-config-8), the
//     entry's declared registered runtime serves the job's function there —
//     the persona's model binding governs LOCAL card selection only. This is
//     the operator's Device-A carryover rule 6 in data form ("the coder may use
//     model-o or model-coder, whichever is loaded"): the coding function runs on
//     whichever registered runtime its chain entry declares. The declaration
//     is data, never a guess: an entry whose declared runtime is unknown or
//     unregistered is refused by name.
//   - SERVED-IDENTITY CLAUSE (servedidentity.go, CORE_REQUESTS 2026-11-24
//     R4/R5): on an entry whose served runtime is observed (ServedIdentity —
//     a remote slot, which for a profiled slot holds one registered profile
//     at a time) the job runs only when the observed identity is the one the
//     job states (named model, else pin, else a binding the entry can serve),
//     and the run's identity is the observed one, never the declared anchor.
//   - PERSONA-BINDING SELECTION (a local card entry, and an un-targeted
//     legacy offer): an admitted job runs only when its persona binding
//     resolves to the runtime key this slot's client serves.
//
// Both clauses: never a caller-supplied model name. Positive readiness gates
// every offer admission before use (INV-execution-5/9). The remote-slot
// cold-start/recovery machinery (INV-execution-10) lives in the lifecycle
// package; the actor carries its authenticated wake seam and the bounded probe
// at the wait boundary.
package slot

import (
	"context"
	"encoding/json"

	"github.com/nextark/mg3-core/core/wire"
)

// DrainProof is the positive drain proof (INV-execution-5). After a BACKEND
// STOP it is the strict one: the child is reaped and the exact-card free-VRAM
// floor is met (a host-RAM-excluded resident additionally proves its host-RAM
// release, INV-execution-6). At the JOB BOUNDARY it is the warm no-op drain:
// the run's work is drained and the resident stays loaded (the arbiter
// owns stop/flip). It is data, not a comment: the job boundary consumes it
// and stays open until it is positive (INV-execution-4).
type DrainProof struct {
	// Proven is the positive drain: the child is reaped and the exact-card
	// free-VRAM floor is met (or a remote slot has no local VRAM to drain,
	// INV-execution-9). Anything else keeps the boundary fail-closed.
	Proven bool
	// HostRAMReleased reports a positive host-RAM release measurement for a
	// host-RAM-excluded resident (INV-execution-6). It is false for every
	// ordinary drain (the class does not exist absent its config entry).
	HostRAMReleased bool
}

// ExecutionClient is the transport the slot actor uses to run one job against
// a backend: a local model child (launched from config, drained after the run,
// INV-execution-5) or a frozen remote endpoint (INV-execution-9). The actor
// never names the model; the runtime key it reports is constructor data
// (INV-config-5).
type ExecutionClient interface {
	// Key is the client's own identity: the runtime key a local backend
	// serves, or the remote slot name for a remote slot. It is never a model
	// name in code (INV-config-5).
	Key() string
	// Card is the local card UUID the backend runs on, or "" for a remote slot
	// (a remote slot holds no local GPU lease — INV-execution-9). The actor
	// refuses construction against a client that reports a different card
	// (INV-execution-7: a slot actor never runs another card's backend).
	Card() string
	// Readiness reports positive, verified readiness of the backend (a live,
	// verified endpoint), never "started" (INV-execution-9). The actor probes
	// it at every offer admission BEFORE admitting (INV-execution-5): a stale
	// readiness observation admits nothing.
	Readiness(ctx context.Context) bool
	// Complete runs the job and returns its result. It blocks until the job
	// completes or ctx is done. ctx is the run's own cancellable context
	// (D1's INV-execution-2/3 amendment): it is cancelled exactly for the two
	// cooperative aborts — the client cancel of this exact job and the job
	// wall-clock expiry — which drop the generation REQUEST at the backend
	// transport boundary (the backend stops the job's inference; the model
	// process is never signalled, killed or restarted), and by the actor's
	// own shutdown. A lease renewal failure never cancels it
	// (INV-execution-2). The abort's own transport error (context.Canceled)
	// is the typed cancelled outcome, never a run failure.
	//
	// entry is the chain-entry id of the dispatched offer (the
	// wire.Dispatched.Entry of the offer that admitted the job — e.g.
	// `card-GPU-…` for a local card or `remote-<name>` for a remote slot,
	// INV-queue-15). It is the generation's telemetry join key: the producer
	// records it verbatim as the recorded card identity (Timings.Card,
	// INV-execution-13 / INV-queue-16), for local and remote entries alike.
	// It is never a raw GPU UUID and a remote entry is never recorded absent.
	Complete(ctx context.Context, jobID string, payload json.RawMessage, entry string) (ClientResult, error)
	// Release reports the job boundary's positive drain (INV-execution-5).
	// The job boundary stays open until the proof is positive
	// (INV-execution-4). It NEVER unloads a warm resident (the retired
	// `_release_resident` semantics: the service stays running between jobs;
	// start/stop/flip are the arbiter's decisions): a local card entry's
	// Release is a proven no-op drain, exactly like a remote slot's (no
	// local VRAM to drain, INV-execution-9) — the run's work is drained,
	// the model stays loaded.
	Release() (DrainProof, error)
}

// RuntimeNoPin is the no-pin runtime key ("whatever model is loaded", the
// 2026-10-31 ruling). A job selecting it has no model identity of its own:
// on a non-declaring entry (a local card) the run's runtime stays EMPTY and
// the documented offerEvent.runtime fallback binds it to the client's own
// Key() — what the device holds. Its spelling is the JSON contract's
// `current` and is pinned to config.ModelCurrent by test.
const RuntimeNoPin = "current"

// RuntimeSet is the optional ExecutionClient capability of an entry that
// serves a SET of registered runtimes — a local card's resident plus its
// swappable peers (the retired card_config.py `swappable_peer_units` law:
// "exactly one of resident_unit / these peers may be loaded at a time").
// The persona-binding clause of model selection (INV-execution-8) resolves
// against the whole set; what is LOADED at a moment is the lifecycle's swap
// transaction (exactly one loaded, never two). A client without this
// capability serves exactly its Key() (a remote slot's frozen runtime).
type RuntimeSet interface {
	// Serves reports whether runtimeKey is one of the registered runtimes
	// this entry is configured to serve (config truth: the resident and its
	// swappable peers). A binding outside the set is answered busy exactly
	// like a single-runtime client refusing its non-key.
	Serves(runtimeKey string) bool
	// EnsureRuntime makes runtimeKey this entry's LOADED runtime before the
	// admitted job runs: a different loaded runtime drains and stops first
	// (one swap transaction — never two runtimes resident), the requested
	// one is materialized on demand. It reports whether a backend for the
	// runtime now exists; "started" is never readiness (the probe answers
	// that, INV-execution-5/9). ctx bounds the swap's stop/spawn work only.
	EnsureRuntime(ctx context.Context, runtimeKey string) bool
}

// Selector picks the model a job's persona binding requires, never by a
// caller-supplied model name (INV-execution-8). The lifecycle package wires it
// to the config registry (persona -> model binding, INV-config-10). Its answer
// is the PERSONA-BINDING clause's requirement: LOCAL card selection and the
// un-targeted legacy path; a chain-targeted dispatch to a runtime-declaring
// entry runs the entry's own declared registered runtime instead
// (ChainEntrySelector).
type Selector interface {
	// Select returns the runtime key (the model_key the persona binds to in
	// config) that must serve the job, and ok=false when no model is
	// configured for the persona: an unresolvable binding refuses the offer,
	// it is never defaulted and never taken from the job payload. The binding
	// must resolve on BOTH INV-execution-8 clauses (INV-config-4: it is
	// required job data); it never has to equal a runtime-declaring entry's
	// own declared runtime.
	Select(persona, capability string) (runtimeKey string, ok bool)
}

// ChainEntrySelector is the optional Selector capability that resolves
// INV-execution-8's chain-entry clause from config: the registered runtime a
// chain entry DECLARES it serves (a remote slot's `model` binding,
// INV-config-8; lifecycle.RegistrySelector implements it). A Selector without
// the capability declares nothing — the chain-entry clause then never runs and
// the persona-binding selection answers (fail closed toward the binding match:
// a declaration is never guessed).
type ChainEntrySelector interface {
	// EntryServedRuntime reports the registered runtime key the named chain
	// entry declares it serves (the runtime that serves any job the queue
	// dispatches to that entry). declares=false when the entry is not a
	// runtime-declaring entry (a local card: the persona binding governs its
	// selection). registered=false when the entry declares no runtime, or
	// declares one that is not a registered runtime: the offer is refused by
	// name — never a guessed runtime and never a caller model name.
	EntryServedRuntime(entry string) (runtimeKey string, declares, registered bool)
}

// EntryPinSelector is the optional Selector capability that resolves a
// persona's per-device pin (INV-config-12 `card@model`) on the chain entry an
// offer targets: on THAT entry the persona runs the pinned registered runtime
// whatever its own binding (lifecycle.RegistrySelector implements it). A
// Selector without the capability pins nothing.
type EntryPinSelector interface {
	// EntryPin reports the runtime key the persona pins on entry, and
	// pinned=false for a bare entry.
	EntryPin(persona, entry string) (runtimeKey string, pinned bool)
}

// ClientResult is one backend's parsed completion. It carries the retained
// result plus the fields INV-execution-11 needs to decide whether the
// completion is a tool_calls continuation opportunity. It is exported because
// the lifecycle package's backends build one (they implement
// slot.ExecutionClient, whose Complete returns it).
type ClientResult struct {
	// Err is the completion error. A completion with Err is not accepted, so
	// it is never a tool_calls continuation opportunity.
	Err error
	// Payload is the retained result (a JSON value), empty when none.
	Payload json.RawMessage
	// FinishReason is the completion's finish_reason on the final message.
	FinishReason string
	// ToolCalls is the final assistant message's structured tool calls, parsed
	// from the completion. Empty when the completion carries none.
	ToolCalls []ToolCall
	// Timings is the generation's optional telemetry record (INV-execution-13,
	// D20 §3.1). The producing backend fills it from the completion's
	// usage/timings (lifecycle.ExtractTimings composes the body's measurements
	// with the generation's own facts); it rides the job.result event beside
	// the retained payload and is never interpreted here. Nil is valid
	// (recorded as an unknown record at the wire boundary).
	Timings *wire.Timings
}

// PidSource is an optional ExecutionClient capability: reporting the backend
// child process that currently holds the slot (the slot-actor state's
// held_by_pid — INV-execution-1). The local lifecycle's Backend implements it
// (its child is the process running the model); a client without a backend
// child (a remote slot, INV-execution-9) does not, and its state reports
// held_by_pid null.
type PidSource interface {
	// Pid is the backend child's process id (0 when no child is running).
	Pid() int
}

// ToolCall is one structured tool call the assistant requested. It is exported
// because the lifecycle package's backends build the ones ParseCompletion
// returns.
type ToolCall struct {
	// Name is the tool the assistant called. Empty is malformed (INV-
	// execution-11): a malformed tool argument authorizes no burst.
	Name string
	// Arguments is the parsed tool-call arguments object. Nil is malformed.
	Arguments map[string]any
}

// finishReasonToolCalls is the only finish_reason that can carry a
// continuation opportunity (INV-execution-11).
const finishReasonToolCalls = "tool_calls"

// toolCallTypeFunction is the only structured tool-call type on the real wire
// (OpenAI/llama-server completions).
const toolCallTypeFunction = "function"

// ParseCompletion parses one backend's raw completion payload into a
// ClientResult. It reads the chat-completion shape the queue's continuation
// identity keys on: the final choice's message (its structured tool_calls) and
// finish_reason. It never names a model.
//
// INV-execution-5 (the answer rule, 2026-11-14): a completion is ACCEPTED only
// as an answer — the backend ended the turn (a non-empty finish_reason: the
// backend's own end, `stop`/`length`/`tool_calls`/…) AND the final message
// carries output (content, reasoning_content or tool_calls). A body that
// parses but is not an answer keeps its payload (a cancel that cut the turn
// short still retains it, abortResult) and reports the named
// `result_invalid:<detail>` failure — never a done receipt for a turn the
// backend never finished (the excluded_runtime-deepseek job of 2026-11-14 whose engine
// was ended mid-request was stored done with empty content and no finish
// reason). A reasoning-only `length` turn IS an answer: the backend ended it
// at the caller's own token budget and the body says so.
func ParseCompletion(payload []byte) ClientResult {
	var comp chatCompletion
	if err := json.Unmarshal(payload, &comp); err != nil {
		// 2026-10-29 wiring-audit decision (factory fix, invariant 2): an
		// unparseable result body is a NAMED terminal (`result_invalid:<detail>`)
		// — never a generic run failure, never a fake success. The detail is a
		// fixed contract phrase (never raw payload content).
		return ClientResult{Err: errIncompleteCompletionMsg{detail: "the stored result is not a chat.completion body"}}
	}
	if len(comp.Choices) == 0 {
		// A completion with no choice is not accepted (no final message).
		return ClientResult{Err: errIncompleteCompletionMsg{detail: "the stored result carries no completion choice"}}
	}
	choice := comp.Choices[len(comp.Choices)-1]
	if choice.FinishReason == "" {
		return ClientResult{Payload: payload, Err: errIncompleteCompletionMsg{
			detail: "the completion carries no finish reason (the backend never ended the turn)", unfinished: true}}
	}
	if !choice.Message.carriesOutput() {
		return ClientResult{Payload: payload, Err: errIncompleteCompletionMsg{
			detail: "the completion carries no answer (no content, reasoning or tool call)", unfinished: true}}
	}
	return ClientResult{
		Payload:      payload,
		FinishReason: choice.FinishReason,
		ToolCalls:    parseToolCalls(choice.Message.ToolCalls),
	}
}

// chatCompletion is the completion shape the queue's continuation identity reads.
type chatCompletion struct {
	Choices []chatChoice `json:"choices"`
}

// chatChoice is one completion choice: the final message and its finish_reason.
type chatChoice struct {
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// chatMessage is one assistant message: its role, its output (content,
// reasoning_content) and structured tool calls.
type chatMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        []toolCallRaw   `json:"tool_calls"`
}

// carriesOutput reports whether the message holds any output: tool calls
// (well-formed or not — a malformed call is INV-execution-11's no-burst, not
// an absent answer), reasoning, or content (a non-empty string, or a
// non-empty array of content parts). Null or "" content is no output.
func (m chatMessage) carriesOutput() bool {
	if len(m.ToolCalls) > 0 || m.ReasoningContent != "" {
		return true
	}
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		return text != ""
	}
	var parts []json.RawMessage
	return json.Unmarshal(m.Content, &parts) == nil && len(parts) > 0
}

// toolCallRaw is one raw tool call in the real OpenAI/llama-server shape
// ({"id":..,"type":"function","function":{"name":..,"arguments":"<json>"}}).
// This is the shape the deployment's own admission validates
// (worker_core/_final_completion.py, _stream_tools.py): arguments is a JSON
// STRING encoding a JSON object, never a bare object.
type toolCallRaw struct {
	Type     string        `json:"type"`
	ID       string        `json:"id"`
	Function *functionCall `json:"function"`
}

// functionCall is the called function: its name and its arguments string.
type functionCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// parseToolCalls flattens the raw tool calls into toolCalls, preserving order.
// Each element must match the real shape (type "function", a non-empty unique
// id, a non-empty function name, and arguments that are a JSON string encoding
// a JSON object); an element that does not is reported as a zero ToolCall (nil
// arguments), so BuildCompletion rejects the completion as malformed and no
// burst is authorized (INV-execution-11).
func parseToolCalls(raw []toolCallRaw) []ToolCall {
	out := make([]ToolCall, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, r := range raw {
		if r.Type != toolCallTypeFunction || r.ID == "" || seen[r.ID] || r.Function == nil {
			out = append(out, ToolCall{})
			continue
		}
		seen[r.ID] = true
		args := parseToolArguments(r.Function.Arguments)
		if r.Function.Name == "" || args == nil {
			out = append(out, ToolCall{})
			continue
		}
		out = append(out, ToolCall{Name: r.Function.Name, Arguments: args})
	}
	return out
}

// parseToolArguments reads the tool-call arguments: a JSON string encoding a
// JSON object. Nil when the arguments are absent, not a JSON string, not valid
// JSON, or not a JSON object (the deployment's exact malformed rule).
func parseToolArguments(raw json.RawMessage) map[string]any {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

// CompletionSignal is the INV-execution-11 completion signal: the retained
// result plus whether the completion is a tool_calls continuation opportunity
// and the executed runtime (the model_key of the backend that served the job).
// The two fields ride the D15 job.result event as sibling fields beside the
// retained payload, not inside it.
type CompletionSignal struct {
	// Retained is the result payload, already strict-JSON-encoded (INV-queue-2:
	// a done receipt without a retained result is not a usable completion).
	// Empty when the run failed; the actor reports a job.error for an empty
	// retained (wire.Result.Validate rejects it as a result).
	Retained json.RawMessage
	// ToolFollowup is true only for an accepted, error-free, QUIESCENT
	// tool_calls completion (INV-execution-11). The queue starts the
	// continuation burst on the first such completion (INV-queue-13).
	ToolFollowup bool
	// ExecutedRuntime is the model_key of the backend that served the job —
	// the fourth member of the continuation identity. tool_followup without it
	// is malformed at the wire boundary (INV-execution-11).
	ExecutedRuntime string
	// ExecutedEntry is the chain entry (card or remote slot id) whose actor
	// ran the job: the device, which the runtime key alone does not name
	// (one key can be served by more than one entry, INV-execution-8). The
	// actor stamps its own entry (Actor.completion); "" for an actor that
	// serves no named entry.
	ExecutedEntry string
	// Status is the job's terminal status (INV-execution-3): the cancelled
	// path reports wire.ResultStatusCancelled after the quiescence proof; the
	// empty status is the ordinary completion and reads as
	// wire.ResultStatusDone at the wire boundary (the wire owns the
	// vocabulary — core/wire.Result).
	Status string
	// Timings is the optional INV-execution-13 telemetry record (D20 §3.1) of
	// this generation. The backend's usage/timings extraction (the E1
	// telemetry packet) fills it at the client seam; MISSING timings is valid
	// and is recorded as unknown at the wire boundary.
	Timings *wire.Timings
}

// BuildCompletion evaluates one backend completion against the INV-
// execution-11 rule: tool_followup is true only for an accepted, error-free
// completion whose final assistant message carries non-empty structured tool
// calls with finish_reason tool_calls, and every tool call carries a usable
// name and a parsed arguments object (a malformed tool argument authorizes no
// burst). The executed runtime is the model_key the backend served (INV-queue-13
// continuation identity); the telemetry record rides through untouched
// (INV-execution-13). Cancellation is applied at the job boundary (the actor
// zeroes ToolFollowup and sets the cancelled status on that path).
func BuildCompletion(result ClientResult, runtimeKey string) CompletionSignal {
	sig := CompletionSignal{
		Retained:        result.Payload,
		ExecutedRuntime: runtimeKey,
		Timings:         result.Timings,
	}
	if result.Err != nil || len(result.Payload) == 0 || string(result.Payload) == "null" {
		// A parse error or a no-payload completion is not accepted — no
		// continuation (INV-execution-11).
		return sig
	}
	if result.FinishReason != finishReasonToolCalls {
		return sig
	}
	if len(result.ToolCalls) == 0 {
		// finish_reason tool_calls with no tool call is malformed (the
		// contract requires non-empty structured tool_calls).
		return sig
	}
	for _, tc := range result.ToolCalls {
		if tc.Name == "" || tc.Arguments == nil {
			// A malformed tool argument authorizes no burst (INV-execution-11).
			return sig
		}
	}
	sig.ToolFollowup = true
	return sig
}

// WireResult maps the signal onto the D15 job.result event (INV-execution-11):
// tool_followup and executed_runtime ride as sibling fields beside the
// retained payload (never inside the retained envelope); Status carries the
// terminal status (INV-execution-3: the cancelled path reports
// wire.ResultStatusCancelled after the quiescence proof) and Timings the
// INV-execution-13 telemetry record. At is the caller's clock anchor. The
// mapping is mechanical; the INV-execution-3/11 rules live in the signal's
// construction.
func (sig CompletionSignal) WireResult(jobID string, at float64) wire.Result {
	return wire.Result{
		JobID:           jobID,
		Payload:         sig.Retained,
		ToolFollowup:    sig.ToolFollowup,
		ExecutedRuntime: sig.ExecutedRuntime,
		ExecutedEntry:   sig.ExecutedEntry,
		Status:          sig.Status,
		Timings:         sig.Timings,
		At:              at,
	}
}

// errIncompleteCompletion is the sentinel error a malformed/absent completion
// reports: no choice, or a JSON value the actor cannot read as a chat
// completion. Not an accepted completion, so it authorizes no tool_calls
// continuation opportunity (INV-execution-11).
var errIncompleteCompletion = errIncompleteCompletionMsg{
	detail: "the stored result carries no completion choice",
}

// errIncompleteCompletionMsg is the typed error value; its detail is the
// `<detail>` of the named terminal the actor publishes for it
// (`result_invalid:<detail>`, 2026-10-29 wiring-audit decision). The details
// are fixed contract phrases, never raw payload content. unfinished marks a
// body that parsed as a completion but is not an answer (no finish reason, no
// output): the shape a cooperative abort leaves, so a cancelled run keeps its
// typed cancelled outcome (abortResult) while an uncancelled one fails.
type errIncompleteCompletionMsg struct {
	detail     string
	unfinished bool
}

func (e errIncompleteCompletionMsg) Error() string {
	return "completion is not a parsed chat completion: " + e.detail
}

// RuntimeLease is the optional LeaseAPI capability of a lease whose acquire
// names the job's own runtime instead of the entry's resident: the arbiter
// decides on the runtime the job loads (the host-lock spare, CO-18c). The
// host-RAM-excluded class also needs a lease of its own, whose admission and
// start grant key on the disclosed unit (DisclosesRuntime; INV-arbiter-12,
// INV-execution-6, docs/contracts/excluded_runtime.md).
type RuntimeLease interface {
	// DisclosesRuntime reports whether a lease for runtimeKey must be its own
	// (a held lease of another runtime can never carry it).
	DisclosesRuntime(runtimeKey string) bool
	// AcquireRuntime is Acquire naming runtimeKey as the demanded unit.
	AcquireRuntime(jobID string, priority int, runtimeKey string, payload json.RawMessage) (LeaseOutcome, error)
}

// RuntimeDrainer is the optional ExecutionClient capability of an entry that can
// unload a runtime and prove it. A RuntimeLease's runtime is drained BEFORE its
// lease is released: the lease is what holds the host lock, so the lock must
// outlive the RAM it protects (INV-arbiter-12, docs/contracts/excluded_runtime.md).
type RuntimeDrainer interface {
	// DrainRuntime unloads runtimeKey if it is loaded. A nil return proves the
	// release; an error keeps the lease, and the caller tries again.
	DrainRuntime(ctx context.Context, runtimeKey string) error
}

// RunIdentity is the admitted caller and session of one run, for the runtimes
// whose cache identity binds to them, and the identity the run was admitted
// under. It rides the run's context so the client contract keeps its one shape.
type RunIdentity struct {
	// Runtime is the identity admission ran the job under (offerEvent.runtime:
	// on a ServedIdentity entry the observed identity, R4); "" = the client's
	// own key. The client stamps its telemetry model with it.
	Runtime string
	Subject string
	Session string
}

type runIdentityKey struct{}

// WithRunIdentity carries the run's identity on its context.
func WithRunIdentity(ctx context.Context, id RunIdentity) context.Context {
	return context.WithValue(ctx, runIdentityKey{}, id)
}

// RunIdentityFrom reads the run's identity (zero when none was carried).
func RunIdentityFrom(ctx context.Context) RunIdentity {
	id, _ := ctx.Value(runIdentityKey{}).(RunIdentity)
	return id
}
