package wire

import (
	"bytes"
	"encoding/json"
	"strings"
)

// The control<->execution boundary (D15).
//
// The control process and the execution process communicate only through a
// minimal, typed, JSON-over-localhost event stream (the lease API stays HTTP
// for out-of-tree consumers). The events below are the stable vocabulary of
// that boundary. They are data-only: they carry a job identity, a persona, a
// capability and a priority — config-derived values — never a model name or a
// card number CHOSEN BY CODE, so the wire stays deployment-agnostic
// (INV-config-5). "Role" is dead vocabulary: the concept is the PERSONA
// (operator decision 2026-10-25; the registry's persona entry). Exceptions as
// data: job.result carries an opaque executed_runtime key for the queue's
// continuation identity (INV-execution-11), which the queue compares but never
// interprets as a model, and an optional timings record (INV-execution-13,
// D20) whose model/card fields are recorded telemetry, never routing inputs.
//
// Every event below is a value that can do three things to itself:
//
//   - report its Kind() for wire framing,
//   - Validate() its own fields,
//   - round-trip through JSON.
//
// DecodePayload reads a frame's payload into the concrete event for the
// frame's Kind; DecodeEvent does the same for an object carrying its kind.
//
// Files are split by domain, each small and cohesive (see doc.go).
//
// Event kinds:
//
//   - Control → execution: job.dispatched (the queue's dispatch decision;
//     carries the admitted priority unchanged per INV-queue-4), job.cancel,
//     runtime.grant (the arbiter's start/stop/flip decision record for a chain
//     entry's runtime — runtimegrant.go, the disclosed decision transport; the
//     execution plane's grant-gated start transactions consume it,
//     INV-execution-5/6), runtime.wake (the remote-slot wake demand —
//     runtimewake.go, the disclosed wake transport; the named entry's actor's
//     authenticated wake seam consumes it, INV-execution-10) and
//     profile.demand (the named-profile demand feed — profiledemand.go, the
//     disclosed demand-only transport; the named entry's actor's switch policy
// consumes it, INV-queue-17), runtime.stop and runtime.start (the Device-A lifecycle route family's stop/start demands — runtimestop.go / runtimestart.go, the disclosed transports; the named slot's entry's device control channel consumes them).
//   - Execution → control: job.offer_ack (the execution-side answer to an
//     offer, driving the queue's INV-queue-8 backoff taxonomy),
//     job.cancel_ack (the cancellation ack, INV-execution-3), job.progress,
//     job.result (the retained result envelope, carrying the terminal status
//     and the optional telemetry record), job.error, job.quiescent, and
//     profile.state (the execution plane's actually-loaded profile set and
//     readiness — profilestate.go, the one disclosed addition) and
// slot.state (the slot actor's phase snapshot — slotstate.go, the disclosed state-truth addition; the control's slot-idle sink consumes it for the zombie reconcile).
//
// These are the only new wire types in this packet. Changing a Kind value is a
// breaking wire change requiring consumer review.

// EventKind values are the stable boundary vocabulary.
const (
	EventDispatched = "job.dispatched"
	EventCancel     = "job.cancel"
	EventCancelAck  = "job.cancel_ack"
	EventOfferAck   = "job.offer_ack"
	EventProgress   = "job.progress"
	EventResult     = "job.result"
	EventError      = "job.error"
	EventQuiescent  = "job.quiescent"
	// EventProfileState is the execution plane's state report (see
	// profilestate.go — the disclosed wire addition of the execution
	// composition packet).
	EventProfileState = "profile.state"
	// EventRuntimeGrant is the arbiter's runtime decision record (see
	// runtimegrant.go — the disclosed wire addition carrying start/stop/flip
	// decisions to the execution plane's start transactions).
	EventRuntimeGrant = "runtime.grant"
	// EventRuntimeWake is the remote-slot wake demand (see runtimewake.go —
	// the disclosed wire addition carrying the wake route's demand to the
	// named entry's actor's authenticated wake seam).
	EventRuntimeWake = "runtime.wake"
	// EventProfileDemand is the named-profile demand feed (see
	// profiledemand.go — the disclosed demand-only wire addition carrying the
	// queue's named-model hold demand and the operator's explicit selection to
	// the named entry's actor's switch policy).
	EventProfileDemand = "profile.demand"
	// EventSlotState is the slot actor's phase report (see slotstate.go — the disclosed state-truth wire addition; the plane's actor emits it at its state-change cadence and the control's slot-idle sink reconciles the zombie running rows).
	EventSlotState = "slot.state"
	// EventRuntimeStop is the Device-A lifecycle route family's stop demand (see runtimestop.go — the disclosed wire addition carrying the stop route's demand to the named slot's entry's device control channel: the device-side graceful stop).
	EventRuntimeStop = "runtime.stop"
	// EventRuntimeStart is the Device-A lifecycle route family's start demand (see
	// runtimestart.go — the disclosed wire addition carrying the start route's
	// demand to the named slot's entry's device control channel: the wake
	// seam's own relaunch, the frozen startup with no model selection).
	EventRuntimeStart = "runtime.start"
	// EventLifecycleResult is the execution plane's correlated answer of one
	// lifecycle verb (see lifecycle_result.go — the disclosed wire addition carrying the transition's drain proof or refusal back to the control side, so the caller reads stopped/started or switch_not_idle instead of only a submission receipt, review 2026-12-11 blocker 1).
	EventLifecycleResult = "lifecycle.result"
	// EventRuntimeRestart is the config-driven resident restart demand (see
	// restartdemand.go — the disclosed wire addition carrying the restart
	// verb's {entry, unit, epoch} demand to the execution plane's
	// Manager.Restart: drain-then-restore around the stop, never a release of
	// the interactive hold).
	EventRuntimeRestart = "runtime.restart"
	// EventRestartResult is the execution plane's correlated answer of one
	// restart demand (see restartdemand.go — the disclosed wire addition
	// carrying `restored` or the named refusal back to the control side, the
	// lifecycle family's result shape with the demand's epoch echoed).
	EventRestartResult = "restart.result"
)

// Event is one control<->execution boundary message. Exactly one concrete event
// implements it for a given Kind.
type Event interface {
	// Kind is the stable frame discriminator.
	Kind() string
	// Validate checks the event's own fields, or returns a *WireError.
	Validate() error
}

// DecodeEvent reads a tagged boundary frame (the kind as a member of the
// event object) into the concrete event for its Kind. An unknown or malformed
// Kind is a protocol error. The stream itself carries the kind in the frame
// envelope, so its consumers call DecodePayload directly.
func DecodeEvent(b []byte) (Event, error) {
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, NewWireError("decode_event", "event must carry a kind: "+err.Error(), severityHigh)
	}
	return DecodePayload(probe.Kind, b)
}

// DecodePayload reads one event payload into the concrete event for kind: the
// one owner of "decode this kind's payload" for both stream ends (the
// listener's routeFrame, the client's decodeInbound) and DecodeEvent. The
// payload must be a JSON object — any other valid JSON (a scalar, an array,
// null) is the named decode_event wire error, never a panic or a zero-value
// event. A decoded event is returned with its own Validate result. An unknown
// kind is the named unknown_event error.
func DecodePayload(kind string, payload json.RawMessage) (Event, error) {
	switch kind {
	case EventDispatched:
		return decodeAs[Dispatched](kind, payload)
	case EventCancel:
		return decodeAs[Cancel](kind, payload)
	case EventCancelAck:
		return decodeAs[CancelAck](kind, payload)
	case EventOfferAck:
		return decodeAs[OfferAck](kind, payload)
	case EventChunk:
		return decodeAs[Chunk](kind, payload)
	case EventProgress:
		return decodeAs[Progress](kind, payload)
	case EventResult:
		return decodeAs[Result](kind, payload)
	case EventError:
		return decodeAs[Err](kind, payload)
	case EventQuiescent:
		return decodeAs[Quiescent](kind, payload)
	case EventProfileState:
		return decodeAs[ProfileState](kind, payload)
	case EventRuntimeGrant:
		return decodeAs[RuntimeGrant](kind, payload)
	case EventRuntimeWake:
		return decodeAs[RuntimeWake](kind, payload)
	case EventProfileDemand:
		return decodeAs[ProfileDemand](kind, payload)
	case EventSlotState:
		return decodeAs[SlotState](kind, payload)
	case EventRuntimeStop:
		return decodeAs[RuntimeStop](kind, payload)
	case EventRuntimeStart:
		return decodeAs[RuntimeStart](kind, payload)
	case EventLifecycleResult:
		return decodeAs[LifecycleResult](kind, payload)
	case EventRuntimeRestart:
		return decodeAs[RuntimeRestart](kind, payload)
	case EventRestartResult:
		return decodeAs[RestartResult](kind, payload)
	default:
		return nil, NewWireError("unknown_event", "unknown event kind "+kind, severityHigh)
	}
}

// decodeAs unmarshals an object payload into E and validates it. A strict
// decoder that names its own wire error (ProfileDemand's
// invalid_profile_demand) keeps its code; any other decode failure is the
// named decode_event error for the kind.
func decodeAs[E Event](kind string, payload json.RawMessage) (Event, error) {
	if p := bytes.TrimLeft(payload, " \t\r\n"); len(p) == 0 || p[0] != '{' {
		return nil, NewWireError("decode_event", kind+": payload must be a JSON object", severityHigh)
	}
	var e E
	if err := json.Unmarshal(payload, &e); err != nil {
		if we, ok := err.(*WireError); ok {
			return nil, we
		}
		return nil, NewWireError("decode_event", kind+": "+err.Error(), severityHigh)
	}
	return e, e.Validate()
}

// Dispatched is the queue's dispatch decision: hand the job to execution for a
// chain entry, carrying the admitted priority unchanged (INV-queue-4). It
// carries the job identity, the persona and capability the job requires, the
// priority the queue assigned — nothing that lets execution reclassify the job
// — and the job's payload (the admitted request body) so execution can run it.
//
// Entry is the one targeting field (INV-queue-15): the chain entry this offer
// targets — an opaque config id (a local card or a remote slot,
// indistinguishable, INV-config-5) taken from the persona's declared
// card_chain, never a card CHOSEN BY CODE. It is data, like capability. Empty
// on the legacy un-targeted offer (a persona with no declared chain): the
// entry choice then belongs to the execution side.
type Dispatched struct {
	JobID      string          `json:"job_id"`
	Subject    string          `json:"subject,omitempty"`
	Persona    string          `json:"persona"`
	Capability string          `json:"capability"`
	Priority   int             `json:"priority"`
	SessionID  string          `json:"session_id,omitempty"`
	Entry      string          `json:"entry,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	// OfferSeq is the identity of the frame that carried this offer: its
	// envelope seq (stream.go rule 1, unique per control process and kept by
	// the retransmit). It is not on the wire: the receiving stream client
	// stamps it, and every answer echoes it (OfferAck.OfferSeq, N-4b).
	OfferSeq int64 `json:"-"`
	// OfferEpoch is the epoch of the control process that sent the frame
	// (its hello's Epoch on the connection the frame arrived on): the seq is
	// unique per control process only. Not on the wire; stamped like
	// OfferSeq and echoed as OfferAck.OfferEpoch (N-4c).
	OfferEpoch string `json:"-"`
	// Starved: the job is due at this offer — its wait has reached its
	// band's wait window (the queue's one window table, INV-queue-6). Every policy hold yields to it (INV-queue-7), the
	// slot's park included (CO-63d). Data from the queue, never re-derived by
	// execution. The JSON name stays `starved`.
	Starved bool `json:"starved,omitempty"`
	// NamedModel is the job's named model (INV-queue-14's opaque identity,
	// the queue row's named_model), carried so the entry that runs the job
	// can hold it to exactly that identity (INV-execution-8's served-identity clause). Data from the queue, compared and
	// never interpreted; omitted when the job names none. An execution from
	// before it ignores the field.
	NamedModel string `json:"named_model,omitempty"`
	// The render job's facts (C.4): JobKind (wire
	// name `job_kind`: neither `Kind` nor `kind` is free — Kind is the Event
	// method and `kind` the frame envelope's event key) is
	// "render" for a render job and empty for an LLM job. A render offer goes
	// to the gateway's render lane, never to the execution plane; the lane
	// claims the card for the executor with them (owner render:<job_id>,
	// client = Executor). Omitted on an LLM offer.
	JobKind      string `json:"job_kind,omitempty"`
	Executor     string `json:"executor,omitempty"`
	ExternalRef  string `json:"external_ref,omitempty"`
	RenderModel  string `json:"render_model,omitempty"`
	MinVRAMMB    int    `json:"min_vram_mb,omitempty"`
	HostRAMBytes int64  `json:"host_ram_bytes,omitempty"`
}

// DispatchKindRender is Dispatched.JobKind for a render job.
const DispatchKindRender = "render"

// Kind implements Event.
func (Dispatched) Kind() string { return EventDispatched }

// Validate checks a Dispatched. The priority range is the admitted-priority
// band (INV-queue-3 as amended 2026-12-14: declared 0-5, 0 = the operator's P0
// root lane); a priority outside 0-5 means the queue handed a value it never
// should have, which is a boundary error. Entry is optional data and is never
// interpreted here (INV-config-5).
func (d Dispatched) Validate() error {
	if d.JobID == "" {
		return NewWireError("invalid_dispatched", "job_id is required", severityHigh)
	}
	if d.Persona == "" {
		return NewWireError("invalid_dispatched", "persona is required", severityHigh)
	}
	if d.Capability == "" {
		return NewWireError("invalid_dispatched", "capability is required", severityHigh)
	}
	if d.Priority < 0 || d.Priority > 5 {
		return NewWireError("invalid_dispatched", "priority must be in 0-5", severityHigh)
	}
	if len(d.Payload) > 0 && !json.Valid(d.Payload) {
		return NewWireError("invalid_dispatched", "payload must be valid JSON when present", severityHigh)
	}
	return nil
}

// Cancel asks execution to cancel a job.
type Cancel struct {
	JobID  string `json:"job_id"`
	Reason string `json:"reason,omitempty"`
}

// Kind implements Event.
func (Cancel) Kind() string { return EventCancel }

// Validate checks a Cancel.
func (c Cancel) Validate() error {
	if c.JobID == "" {
		return NewWireError("invalid_cancel", "job_id is required", severityHigh)
	}
	return nil
}

// CancelAckStateCancelling is the cancellation ack state (the contract's
// {"state":"cancelling"}): execution observed the cancellation of the exact job
// and the job is cancelling. The terminal status "cancelled" follows on
// job.result after the quiescence proof (INV-execution-3).
const CancelAckStateCancelling = "cancelling"

// CancelAck is execution's answer to a job.cancel (INV-execution-3): it
// observed the cancellation of the exact job and that job is now cancelling.
// It is not a terminal outcome — the terminal status "cancelled" rides
// job.result (Result.Status) after the quiescence proof. The state vocabulary
// is closed: a consumer that sees anything else has a protocol error, not a
// guess. (This is the typed wire replacement for the execution packet's
// packet-owned slot.CancelAck stand-in; the execution lane migrates to it.)
type CancelAck struct {
	JobID string `json:"job_id"`
	// State is the ack state; the only value is CancelAckStateCancelling.
	State string `json:"state"`
}

// Kind implements Event.
func (CancelAck) Kind() string { return EventCancelAck }

// Validate checks a CancelAck against the closed state set.
func (c CancelAck) Validate() error {
	if c.JobID == "" {
		return NewWireError("invalid_cancel_ack", "job_id is required", severityHigh)
	}
	switch c.State {
	case CancelAckStateCancelling:
	default:
		return NewWireError("invalid_cancel_ack", "state must be "+CancelAckStateCancelling+", got "+c.State, severityHigh)
	}
	return nil
}

// OfferAck is execution's synchronous answer to a dispatched offer. The queue
// maps it to its offer-outcome taxonomy (accepted | busy | refused), which
// drives the INV-queue-8 backoff decision. The outcome vocabulary is closed:
// a consumer that sees anything else is a protocol error, not a guess.
//
// OfferSeq names the job.dispatched frame the answer is for (its envelope
// seq, Dispatched.OfferSeq; N-4b): the listener resolves an offer only with
// an answer naming its frame, so a late answer to a frame the offer bound
// dropped never resolves a fresh offer of the same job. A peer whose hello
// announces frame_acks always sets it; absent (0) is a peer from before it.
// OfferEpoch names the control process the frame came from
// (Dispatched.OfferEpoch, N-4c): the seq restarts with that process, so an
// answer replayed after a control restart names another epoch. A peer whose
// hello announces epoch_acks always echoes it.
//
// Cause names why a busy answer is busy when the slot knows a cause that only
// an event can end (CO-9, closed set below; absent = no named cause, the
// queue's refusal ladder paces the re-offer). RetryAfterSecs rides with it:
// the arbiter's own hint, the earliest moment its answer can change without
// such an event (its `retry_after_secs`; 0 = none given). A control from
// before them ignores both; an execution from before them never sets them.
//
// Reason (2026-12-10, docs/FINDINGS-card-a-flip-wedge-20261210.md) names the
// refusal's substance in words beside Cause: the arbiter's own decision
// message ("flip: the card's resident is being stopped", "flip hold", ...).
// Cause is a code that says ONLY that something is held; the queue's view
// used to stop there and a wedge could not be read off it. The fact is
// presentational — it never changes the hold ladder (the cause keys it) —
// and rides the lease refusal's `reason` (shared/spec/lease.json) through the
// slot's lease client. Absent when the refusal names no detail; a control or
// execution from before it ignores it.
type OfferAck struct {
	JobID      string `json:"job_id"`
	OfferSeq   int64  `json:"offer_seq,omitempty"`
	OfferEpoch string `json:"offer_epoch,omitempty"`
	Outcome    string `json:"outcome"`
	Cause      string `json:"cause,omitempty"`
	// RetryAfterSecs is meaningful only with Cause.
	RetryAfterSecs int `json:"retry_after_secs,omitempty"`
	// Reason is the refusal's substance in words, meaningful only with Cause.
	Reason string `json:"reason,omitempty"`
}

// OfferAck outcomes (closed set).
const (
	OfferOutcomeAccepted = "accepted"
	OfferOutcomeBusy     = "busy"
	OfferOutcomeRefused  = "refused"
)

// OfferCauseLeaseHeld: the arbiter refused the slot's lease because a live
// holder has the card (its `busy` answer or the `yielded` outcome). Nothing
// changes that answer until a hold on the card ends.
const OfferCauseLeaseHeld = "lease_held"

// LeaseReasonHigherPriorityWaiter is the arbiter's reason code for a
// waiting-claim refusal. Eligibility can differ between jobs in one band.
const LeaseReasonHigherPriorityWaiter = "higher_priority_waiter"

// Kind implements Event.
func (OfferAck) Kind() string { return EventOfferAck }

// Validate checks an OfferAck against the closed outcome set.
func (o OfferAck) Validate() error {
	if o.JobID == "" {
		return NewWireError("invalid_offer_ack", "job_id is required", severityHigh)
	}
	switch o.Outcome {
	case OfferOutcomeAccepted, OfferOutcomeBusy, OfferOutcomeRefused:
	default:
		return NewWireError("invalid_offer_ack", "outcome must be accepted|busy|refused, got "+o.Outcome, severityHigh)
	}
	switch {
	case o.RetryAfterSecs < 0 || (o.RetryAfterSecs > 0 && o.Cause == ""):
		return NewWireError("invalid_offer_ack", "retry_after_secs rides a cause and is never negative", severityHigh)
	case o.Cause == "":
		// A reason without a cause names nothing the hold ladder keys on;
		// it is inert, never an error (a peer from before it omits both).
	case o.Cause != OfferCauseLeaseHeld:
		return NewWireError("invalid_offer_ack", "cause must be "+OfferCauseLeaseHeld+" or absent, got "+o.Cause, severityHigh)
	case o.Outcome != OfferOutcomeBusy:
		return NewWireError("invalid_offer_ack", "a cause names a busy answer, got outcome "+o.Outcome, severityHigh)
	}
	return nil
}

// Progress reports a job's forward progress. Bytes is the byte offset of output
// produced so far; At is the clock anchor the execution side injected.
type Progress struct {
	JobID string  `json:"job_id"`
	Bytes int64   `json:"bytes,omitempty"`
	At    float64 `json:"at"`
}

// Kind implements Event.
func (Progress) Kind() string { return EventProgress }

// Validate checks a Progress.
func (p Progress) Validate() error {
	if p.JobID == "" {
		return NewWireError("invalid_progress", "job_id is required", severityHigh)
	}
	return nil
}

// Result carries the retained result envelope back to the queue. Payload is the
// already strict-JSON-encoded result (the queue encodes it before persisting;
// INV-queue-2: a done receipt without a retained result is not a usable
// completion). ToolFollowup reports the INV-execution-11 continuation signal
// (an accepted, error-free, quiescent tool_calls completion); ExecutedRuntime
// is the model_key of the backend that served the job — together they complete
// the INV-queue-13 continuation identity on the durable row. ExecutedEntry is
// the chain entry (card or remote slot id) whose actor ran the job — the
// device, recorded beside the runtime key because one runtime key can be
// served by more than one entry (INV-execution-8: the device-b serves the card-b-q4
// binding), so the key alone never names the device (SE-9). Status is the
// job's terminal status (INV-execution-3: the cancelled path reports
// ResultStatusCancelled after its quiescence proof; an absent status is the
// ordinary completion, ResultStatusDone). CANCELLED PAYLOAD RULE (D1's INV-
// execution-2/3 amendment): a cancelled result MAY carry no retained payload —
// the cooperative abort cut the generation short at the transport boundary and
// there is nothing to retain; a done (or absent-status) result still requires
// its payload exactly as before. Timings is the optional INV-execution-13
// telemetry record (D20 §3.1) recorded beside the payload. At is the clock
// anchor the execution side injected.
type Result struct {
	JobID           string          `json:"job_id"`
	Payload         json.RawMessage `json:"payload"`
	ToolFollowup    bool            `json:"tool_followup,omitempty"`
	ExecutedRuntime string          `json:"executed_runtime,omitempty"`
	ExecutedEntry   string          `json:"executed_entry,omitempty"`
	Status          string          `json:"status,omitempty"`
	Timings         *Timings        `json:"timings,omitempty"`
	At              float64         `json:"at"`
}

// Result terminal statuses (closed set). An absent status ("" ) is the
// ordinary completion and reads as ResultStatusDone: producers that predate
// the field keep a valid result. Errors are not a result status — they ride
// job.error.
const (
	ResultStatusDone      = "done"
	ResultStatusCancelled = "cancelled"
)

// Kind implements Event.
func (Result) Kind() string { return EventResult }

// Validate checks a Result. A done (or absent-status) result must carry a
// present, valid JSON payload: null or empty is not a usable completion
// (INV-queue-2). A CANCELLED result may carry NO retained payload (D1's INV-
// execution-2/3 amendment: the cooperative abort cut the generation short at
// the transport boundary and there is nothing to retain) — when it carries
// one (a success that raced the abort) the payload must still be valid JSON.
// The terminal status is a closed set. The telemetry record (when present)
// must be internally consistent — MISSING timings is valid and recorded as
// unknown later (INV-execution-13); MALFORMED timings (negative, non-finite,
// contradictory) is a wire error, the same discipline as the INV-execution-11
// malformed-signal rejection above.
func (r Result) Validate() error {
	if r.JobID == "" {
		return NewWireError("invalid_result", "job_id is required", severityHigh)
	}
	switch r.Status {
	case "", ResultStatusDone, ResultStatusCancelled:
	default:
		return NewWireError("invalid_result", "status must be "+ResultStatusDone+" or "+ResultStatusCancelled+", got "+r.Status, severityHigh)
	}
	empty := len(r.Payload) == 0 || string(r.Payload) == "null"
	switch {
	case empty:
		if r.Status != ResultStatusCancelled {
			// Only the cancelled terminal may carry no retained result (the
			// abort produced none); a done receipt without one is not a
			// usable completion (INV-queue-2).
			return NewWireError("invalid_result", "result must carry a retained payload", severityHigh)
		}
	case !json.Valid(r.Payload):
		return NewWireError("invalid_result", "result payload is not valid JSON", severityHigh)
	}
	// INV-execution-11: a completion signal that reports tool_followup
	// without an executed runtime is malformed (the queue's continuation
	// identity would be incomplete); the queue authorizes no burst for it.
	if r.ToolFollowup && r.ExecutedRuntime == "" {
		return NewWireError("invalid_result", "tool_followup requires executed_runtime", severityHigh)
	}
	if r.Timings != nil {
		if err := r.Timings.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// CodeResultInvalid is the named job.error code of a result the producer or
// the consumer refused to launder into a done terminal (2026-10-29 wiring-audit
// decision: a result body that is genuinely invalid — unparseable, no choices —
// or a job.result/job.error frame the boundary rejects terminalizes as
// `result_invalid:<detail>`, the queue's named-reason vocabulary; never
// silent, never a fake success).
const CodeResultInvalid = "result_invalid"

// CodeDispatchPayloadTooLarge is the named job.error code of a dispatch
// envelope that can never ride the wire (over MaxFrameSize): a hard
// measured-capacity refusal like context_length_exceeded. The offer path
// TERMINALIZES the job with this code and the queue moves on — the retired
// system's auto-recovery from such jobs (2026-10-30: one 2 MB vision envelope
// head-of-line blocked the entire queue for hours).
const CodeDispatchPayloadTooLarge = "dispatch_payload_too_large"

// Err reports a job's terminal error.
type Err struct {
	JobID string  `json:"job_id"`
	Code  string  `json:"code"`
	Msg   string  `json:"message,omitempty"`
	At    float64 `json:"at"`
	// IncidentID is the execution owner's interruption identity (the queue-fixes
	// design note): the arbiter stop-grant ID of the in-flight stop that
	// killed this run, when the run's failure WAS that stop. It is ADDITIVE
	// and opaque — compared, never interpreted (INV-config-5): the queue's
	// entry breaker dedups a common identified incident by it, independently
	// of timestamps. EMPTY is the valid unknown-cause shape (a terminal that
	// predates the field, or a failure with no identifiable incident — the
	// missing-is-valid discipline, the Timings model): Validate is unchanged
	// and an old peer's frame decodes exactly as before. Never sniffed from
	// the message, never a new code (INV-execution-15).
	IncidentID string `json:"incident_id,omitempty"`
}

// Kind implements Event.
func (Err) Kind() string { return EventError }

// Validate checks an Err.
func (e Err) Validate() error {
	if e.JobID == "" {
		return NewWireError("invalid_error", "job_id is required", severityHigh)
	}
	if strings.TrimSpace(e.Code) == "" {
		return NewWireError("invalid_error", "code is required", severityHigh)
	}
	return nil
}

// Quiescent reports that execution went idle. JobID names the ONE job whose run
// is over (its terminal sent, its routing state cleared): control releases
// exactly that job's generation (INV-gateway-8; FINISH_PLAN CO-65 — a frame
// naming only the capability released every running job of it, and boot
// recovery then terminalized the still-running ones). Capability is the
// config-derived value that was served (INV-config-5), kept non-empty on a
// per-job frame so a control from before CO-65, which ignores job_id, never
// reads it as release-all. No job and no capability is the release-all of a
// drained plane.
type Quiescent struct {
	JobID      string `json:"job_id,omitempty"`
	Capability string `json:"capability"`
	SessionID  string `json:"session_id,omitempty"`
}

// Kind implements Event.
func (Quiescent) Kind() string { return EventQuiescent }

// Validate checks a Quiescent. Every shape decodes: the job-scoped frame; the
// capability-only frame of a peer from before CO-65 (the consumer counts it and
// releases nothing: it names no job); and the EMPTY frame, the documented
// release-all signal ("the listener's documented empty-capability contract":
// the consumer's routeFrame releases every owned generation on it and the
// plane's shutdown path sends exactly it). The validator agrees with the
// implemented protocol on both ends (2026-10-29 wiring-audit decision:
// send-side validation must not refuse the release-all frame), and refusing
// the old shape would end the stream of a peer mid-deploy.
func (q Quiescent) Validate() error {
	return nil
}
