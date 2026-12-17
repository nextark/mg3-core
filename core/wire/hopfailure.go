package wire

import "fmt"

// Hop-failure contract (the typed wire vocabulary, P5).
//
// One owner of the strings here, so Go control/execution and the Python wire
// client (mg3_shared.wire.hop — the same values) log and classify the same
// typed outcomes and no plane re-declares them. The schema home is
// shared/spec/job-hop.json; this file is CONTRACT-ONLY (vocabulary + the
// structured log line), and the boundary that maps a failed hop to a caller
// error logs exactly one line — the blind spot this closes: a failed hop
// produced a client-facing "unavailable" with zero evidence of WHERE it died.
//
// The line never carries a message and never a payload: operation, the typed
// failure code, the typed request phase and the exception TYPE only:
//
//	wire_hop_failure op=dial code=transport_error phase=before_acceptance exc=*net.OpError

// HopFailureCode values (closed set; shared/spec/job-hop.json HopFailureCode):
// the failure class one failed hop maps to at its boundary.
const (
	// CodeHopTransport: the socket hop failed (connect / send / receive).
	CodeHopTransport = "transport_error"
	// CodeHopHTTPStatus: a failed hop riding an HTTP status with no usable
	// error envelope.
	CodeHopHTTPStatus = "http_status"
	// CodeHopProtocol: the response is not usable protocol (not JSON, not an
	// object, or a frame whose payload violates its kind).
	CodeHopProtocol = "wire_protocol_error"
	// CodeHopContract: the response does not match the closed wire contract.
	CodeHopContract = "wire_contract_violation"
	// CodeHopIncomplete: the hop died mid-transfer (partial response or
	// partial write).
	CodeHopIncomplete = "incomplete_response"
	// CodeHopStreamRead: a streaming read died mid-stream.
	CodeHopStreamRead = "stream_read_error"
	// CodeHopCancelled: the hop was cancelled locally before completion.
	CodeHopCancelled = "request_cancelled"
	// CodeHopLocalRejection: the client refused locally before any hop left
	// the process (bad URL, path or id) — never an availability story.
	CodeHopLocalRejection = "local_rejection"
	// CodeHopUnknown: the safe typed fallback for an unknown code at a parse
	// boundary (never free text, never a guessed member).
	CodeHopUnknown = "unknown_hop_failure"
)

// RequestPhase values (closed set; shared/spec/job-hop.json RequestPhase — the
// ported loopback request-phase taxonomy): WHERE in the hop's request
// lifecycle the failure landed.
const (
	// PhaseLocalRejection: refused by the client itself before any request
	// left (validation).
	PhaseLocalRejection = "local_rejection"
	// PhaseBeforeAcceptance: the target never accepted the hop.
	PhaseBeforeAcceptance = "before_acceptance"
	// PhaseAcceptedNoResponse: accepted, then died with no usable answer.
	PhaseAcceptedNoResponse = "accepted_no_response"
	// PhasePartialResponse: a partial transfer, then death.
	PhasePartialResponse = "partial_response"
	// PhaseCompleteResponse: a complete response that classified as failure.
	PhaseCompleteResponse = "complete_response"
	// PhaseProtocolRejection: the response arrived but violates
	// protocol/contract.
	PhaseProtocolRejection = "protocol_rejection"
)

// StreamHopOperation values (closed set; the D15 stream client's hop labels —
// the shared vocabulary's stream subset).
const (
	OpHopDial       = "dial"
	OpHopHandshake  = "handshake"
	OpHopRead       = "read"
	OpHopSend       = "send"
	OpHopRetransmit = "retransmit"
	OpHopUnknown    = "unknown"
)

// ValidHopFailureCode reports whether code is a member of the closed
// hop-failure vocabulary.
func ValidHopFailureCode(code string) bool {
	switch code {
	case CodeHopTransport, CodeHopHTTPStatus, CodeHopProtocol, CodeHopContract,
		CodeHopIncomplete, CodeHopStreamRead, CodeHopCancelled,
		CodeHopLocalRejection, CodeHopUnknown:
		return true
	}
	return false
}

// ValidRequestPhase reports whether phase is a member of the closed
// request-phase vocabulary.
func ValidRequestPhase(phase string) bool {
	switch phase {
	case PhaseLocalRejection, PhaseBeforeAcceptance, PhaseAcceptedNoResponse,
		PhasePartialResponse, PhaseCompleteResponse, PhaseProtocolRejection:
		return true
	}
	return false
}

// ValidHopOperation reports whether op is a member of the closed operation
// vocabulary.
func ValidHopOperation(op string) bool {
	switch op {
	case OpHopDial, OpHopHandshake, OpHopRead, OpHopSend, OpHopRetransmit,
		OpHopUnknown:
		return true
	}
	return false
}

// TypedHopFailureCode coerces a code arriving at a parse boundary: unknown
// fails closed to CodeHopUnknown (the safe typed fallback).
func TypedHopFailureCode(code string) string {
	if ValidHopFailureCode(code) {
		return code
	}
	return CodeHopUnknown
}

// TypedRequestPhase coerces a phase arriving at a parse boundary: unknown
// fails closed to PhaseAcceptedNoResponse (the mechanical default).
func TypedRequestPhase(phase string) string {
	if ValidRequestPhase(phase) {
		return phase
	}
	return PhaseAcceptedNoResponse
}

// FailurePhaseFor is the mechanical default phase for one failure code (the
// ported default-failure-phase rule). A boundary holding POSITIVE evidence
// sets the phase explicitly instead.
func FailurePhaseFor(code string) string {
	switch TypedHopFailureCode(code) {
	case CodeHopLocalRejection, CodeHopCancelled:
		return PhaseLocalRejection
	case CodeHopHTTPStatus:
		return PhaseCompleteResponse
	case CodeHopProtocol, CodeHopContract:
		return PhaseProtocolRejection
	case CodeHopIncomplete:
		return PhasePartialResponse
	default:
		// transport_error / stream_read_error / unknown: the hop was taken
		// and gave nothing usable back.
		return PhaseAcceptedNoResponse
	}
}

// HopFailure is one failed hop at its boundary: the closed operation, the
// typed failure code, the typed request phase and the error's TYPE name. The
// error itself is retained for the caller but NEVER logged (a message may
// carry request content; the line must stay content-free).
type HopFailure struct {
	Operation string
	Code      string
	Phase     string
	ErrType   string
	Err       error
}

// NewHopFailure builds one typed hop failure. The code and phase are coerced
// through their parse-boundary fallbacks (unknown -> the safe typed member);
// the operation must be a closed member or is coerced to OpHopUnknown; the
// exception type is the concrete error's TYPE NAME only.
func NewHopFailure(op, code, phase string, err error) HopFailure {
	name := ""
	switch err.(type) {
	case nil:
		name = ""
	default:
		name = fmt.Sprintf("%T", err)
	}
	return HopFailure{
		Operation: firstHopOperation(op),
		Code:      TypedHopFailureCode(code),
		Phase:     TypedRequestPhase(phase),
		ErrType:   name,
		Err:       err,
	}
}

func firstHopOperation(op string) string {
	if ValidHopOperation(op) {
		return op
	}
	return OpHopUnknown
}

// LogLine renders the one structured line per failed hop (op/code/phase/exc):
// content-free and greppable. An empty exception type is rendered as exc=-.
func (h HopFailure) LogLine() string {
	name := h.ErrType
	if name == "" {
		name = "-"
	}
	return fmt.Sprintf(
		"wire_hop_failure op=%s code=%s phase=%s exc=%s",
		firstHopOperation(h.Operation),
		TypedHopFailureCode(h.Code),
		TypedRequestPhase(h.Phase),
		name,
	)
}
