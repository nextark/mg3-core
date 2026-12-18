package wire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Control<->execution stream transport (D15).
//
// The two processes exchange the job-level events of dispatch.go over ONE
// localhost TCP stream: control listens, execution connects. The lease API
// stays HTTP for out-of-tree consumers; this stream is the only
// control<->execution channel.
//
// Frame wire form: a 4-byte big-endian length, then a JSON envelope:
//
//	{"seq":1,"ack":0,"kind":"job.dispatched","payload":{...}}
//
// Protocol rules (stable; a change is a breaking boundary change):
//
//  1. seq is per-direction, strictly increasing from 1, one number per frame
//     sent on that direction. It is the deduplication and resync coordinate.
//  2. Delivery is at-least-once, ordered per direction. A receiver MUST
//     deduplicate frames by seq within a generation; a consumer MUST treat a
//     repeated (job_id, seq) as the same event (idempotent), never a second
//     job or a second result.
//  3. ack is the highest contiguous seq the receiver has processed on the
//     OPPOSITE direction. Senders retransmit from their last-acked seq after
//     a reconnect. Every frame piggybacks its sender's current ack (the Frame
//     Ack field); a receiver that accepts a frame and has no outbound frame to
//     carry the ack emits a stream.ack transport frame so the sender's
//     retransmit retention drains promptly (ack-exact retention).
//  4. The first frame in each direction after a connect (or reconnect) is a
//     stream.hello carrying {"last_seq":N} — the sender's last used seq. The
//     receiver answers with its own hello; both sides then retransmit the
//     un-acked frames. No job frame precedes the hello exchange.
//  5. A dead stream alone does NOT release execution ownership of a
//     generation (INV-gateway-8): control marks the peer dormant and the
//     generation stays owned until a job.quiescent for that slot lands or the
//     arbiter reaps the lease. A hello from a reconnecting peer does not
//     release it either.
//  6. Max frame size is MaxFrameSize (1 GiB, the 4-byte framing's practical
//     ceiling since 2026-10-30 — no product limit); larger frames are a
//     protocol error, not a silent truncation.
//  7. stream.ping (EventPing) is transport traffic like stream.ack: its
//     payload is "{}"; it consumes one seq of its direction (rule 1) and
//     piggybacks the sender's current ack (rule 3). The receiver handles it
//     in the transport branch: it advances the ack coordinate and applies the
//     piggybacked ack, and nothing else — no dedup entry, never routed, never
//     retained for retransmit, and no stream.ack answers it (the next
//     outbound frame carries the high-water). Liveness (FINISH_PLAN AU-6,
//     operator ruling R2 2026-11-09: keepalive + idle-reset, never a plain
//     read deadline): a side whose peer's hello announced liveness sends
//     stream.ping every PingInterval and bounds every read by IdleBound,
//     re-armed before each read so any inbound frame resets it. Expiry is a
//     dead stream: rule 5 applies, nothing is released or minted by it alone,
//     and recovery is the reconnect + retransmit of rules 3-4. A peer that
//     does not announce it is neither pinged nor bounded (streamliveness.go).

// MaxFrameSize bounds one frame's envelope bytes (excluding the 4-byte length).
//
// Operator ruling 2026-10-30: the retired working system moved payloads with
// NO size ceiling ("I don't need a limit there if I didn't have one before"),
// so this bound is no product limit — it is the 4-byte framing's practical
// ceiling only. Real payloads (vision envelopes with images, long coder
// contexts) ride freely; the 2026-10-30 regression was the invented 1 MiB
// bound head-of-line blocking the queue. A beyond-bound envelope still
// TERMINALIZES at the offer path (dispatch_payload_too_large) instead of
// squatting — the retired system's auto-recovery behavior.
const MaxFrameSize = 1 << 30

// handshakeTimeout bounds the hello exchange on both peers (2026-10-31: a
// half-open peer must fail the handshake and re-dial, never park the stream
// client or the listener's serveConn forever — the no_conn wedge).
var HandshakeTimeout = 30 * time.Second // var: tests bound it down

// IsFrameTooLarge reports whether err is the frame_too_large protocol error
// (the offer path's auto-recovery trigger).
func IsFrameTooLarge(err error) bool {
	var we *WireError
	return errors.As(err, &we) && we.Code == "frame_too_large"
}

// Frame is one transport envelope. Payload is the job-level event of
// dispatch.go, JSON-encoded; hello frames carry a HelloPayload.
type Frame struct {
	Seq     int64           `json:"seq"`
	Ack     int64           `json:"ack,omitempty"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// HelloPayload is the resync announcement of protocol rule 4.
type HelloPayload struct {
	LastSeq int64 `json:"last_seq"`
	// Liveness announces that the sender runs rule 7's liveness: it pings
	// and bounds its reads on this connection when the peer announces the
	// same. Absent (a peer from before the senders) means neither.
	Liveness bool `json:"liveness,omitempty"`
	// FrameAcks announces that every job.offer_ack this side sends names
	// the frame it answers (OfferAck.OfferSeq, N-4b). Absent (a peer from
	// before it) means its answers name only the job.
	FrameAcks bool `json:"frame_acks,omitempty"`
	// Epoch is the sender's process identity (the control plane's: its pid
	// and kernel start ticks, N-4c). The seq restarts with each control
	// process, so a frame is named by (Epoch, seq). Absent: a control from
	// before it.
	Epoch string `json:"epoch,omitempty"`
	// EpochAcks announces that every job.offer_ack this side sends also
	// names the control epoch its frame came under (OfferAck.OfferEpoch,
	// N-4c). Absent (a peer from before it) means its answers name the seq
	// alone.
	EpochAcks bool `json:"epoch_acks,omitempty"`
}

// DecodeHello reads a hello frame's payload. A payload that is not a
// HelloPayload is a protocol error.
func DecodeHello(hello Frame) (HelloPayload, error) {
	var h HelloPayload
	if err := json.Unmarshal(hello.Payload, &h); err != nil {
		return HelloPayload{}, NewWireError("invalid_hello", "hello payload: "+err.Error(), severityHigh)
	}
	return h, nil
}

// EventHello is the transport-scoped frame kind (rule 4). It is distinct from
// the job-level kinds of dispatch.go; it never reaches a queue or a slot.
const EventHello = "stream.hello"

// EventAck is the transport-scoped frame-ack carrier (rule 3). A receiver
// that accepts a frame emits it when no outbound frame is available to
// piggyback the ack on: the Frame.Ack field carries the processed high-water
// for the peer's direction and the payload is "{}" (the ack coordinate lives
// in the envelope, not the payload). Like EventHello it is transport traffic:
// it never reaches a queue or a slot, and it consumes one seq of its
// direction like every other frame (rule 1).
const EventAck = "stream.ack"

// EventPing is the transport-scoped liveness frame (rule 7): payload "{}",
// one seq of its direction, the piggybacked ack in the envelope. It never
// reaches a queue or a slot, is never retained for retransmit and is never
// answered by a stream.ack.
const EventPing = "stream.ping"

// NewFrame builds one job-level frame. kind must be a job-level kind
// (dispatch.go) or a transport kind (EventHello, EventAck, EventPing).
func NewFrame(kind string, payload json.RawMessage) (Frame, error) {
	if len(payload) == 0 {
		return Frame{}, NewWireError("invalid_frame", "frame payload is required", severityHigh)
	}
	switch kind {
	case EventDispatched, EventCancel, EventChunk, EventCancelAck, EventOfferAck, EventProgress, EventResult, EventError, EventQuiescent, EventProfileState, EventRuntimeGrant, EventRuntimeWake, EventProfileDemand, EventSlotState, EventRuntimeStop, EventRuntimeStart, EventLifecycleResult, EventRuntimeRestart, EventRestartResult, EventHello, EventAck, EventPing:
	default:
		return Frame{}, NewWireError("invalid_frame", "unknown frame kind "+kind, severityHigh)
	}
	return Frame{Kind: kind, Payload: payload}, nil
}

// Validate checks a frame's own fields (seq from 1, kind known, payload
// present and valid JSON). The payload's own Validate (dispatch.go) is the
// consumer's step, applied after DecodeEvent. The check order (seq, then
// payload, then kind) is stable: a doubly-invalid frame reports its first
// problem in that order.
func (f Frame) Validate() error {
	if f.Seq < 1 {
		return NewWireError("invalid_frame", "seq must be >= 1", severityHigh)
	}
	if len(f.Payload) == 0 || !json.Valid(f.Payload) {
		return NewWireError("invalid_frame", "payload must be valid JSON", severityHigh)
	}
	if _, err := NewFrame(f.Kind, f.Payload); err != nil {
		return err
	}
	return nil
}

// validateFields is the decode-path check (same order as Validate) minus the
// payload JSON-validity scan: decodeFrameBody's envelope json.Unmarshal already
// parsed the payload into its RawMessage, so re-scanning a megabyte payload for
// validity would buy nothing. A hand-built frame whose payload may be raw
// bytes calls Validate (which keeps the scan).
func (f Frame) validateFields() error {
	if f.Seq < 1 {
		return NewWireError("invalid_frame", "seq must be >= 1", severityHigh)
	}
	if len(f.Payload) == 0 {
		return NewWireError("invalid_frame", "payload must be valid JSON", severityHigh)
	}
	if _, err := NewFrame(f.Kind, f.Payload); err != nil {
		return err
	}
	return nil
}

func frameBytes(f Frame) ([]byte, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, NewWireError("encode_frame", err.Error(), severityHigh)
	}
	if len(b) > MaxFrameSize {
		return nil, NewWireError("frame_too_large", fmt.Sprintf("%d bytes > %d", len(b), MaxFrameSize), severityHigh)
	}
	return b, nil
}

// EncodeFrame renders the 4-byte length prefix + JSON envelope.
func EncodeFrame(f Frame) ([]byte, error) {
	b, err := frameBytes(f)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b)))
	copy(out[4:], b)
	return out, nil
}

// decodeFrameBody parses one envelope body (no length prefix) into a Frame and
// runs its field validation. The length prefix is the caller's concern:
// DecodeFrame checks it on a framed buffer, ReadFrame checked it when it read
// the four bytes. The payload's JSON validity is the envelope unmarshal's
// own work (it parsed the payload into its RawMessage), so the field checks
// do not scan it a second time (Validate stays the raw-bytes check for a
// hand-built frame).
func decodeFrameBody(body []byte) (Frame, error) {
	var f Frame
	if err := json.Unmarshal(body, &f); err != nil {
		return Frame{}, NewWireError("decode_frame", err.Error(), severityHigh)
	}
	return f, f.validateFields()
}

// DecodeFrame parses one framed envelope from b (it must hold exactly one
// frame).
func DecodeFrame(b []byte) (Frame, error) {
	if len(b) < 4 {
		return Frame{}, NewWireError("short_frame", "need 4 length bytes", severityHigh)
	}
	n := binary.BigEndian.Uint32(b[:4])
	if n == 0 || n > MaxFrameSize {
		return Frame{}, NewWireError("bad_length", fmt.Sprintf("length %d out of range", n), severityHigh)
	}
	if len(b) < 4+int(n) {
		return Frame{}, NewWireError("short_frame", fmt.Sprintf("need %d bytes, have %d", 4+int(n), len(b)), severityHigh)
	}
	return decodeFrameBody(b[4 : 4+int(n)])
}

// WriteFrame writes one framed envelope to w.
func WriteFrame(w io.Writer, f Frame) error {
	b, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ReadFrame reads exactly one framed envelope from r. A read failure keeps
// its cause (errors.Is sees a deadline expiry).
func ReadFrame(r io.Reader) (Frame, error) {
	var lenb [4]byte
	if _, err := io.ReadFull(r, lenb[:]); err != nil {
		return Frame{}, readFrameError(err)
	}
	n := binary.BigEndian.Uint32(lenb[:])
	if n == 0 || n > MaxFrameSize {
		return Frame{}, NewWireError("bad_length", fmt.Sprintf("length %d out of range", n), severityHigh)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return Frame{}, readFrameError(err)
	}
	return decodeFrameBody(body)
}

func readFrameError(err error) *WireError {
	return &WireError{Code: "read_frame", Message: err.Error(), Severity: severityHigh, cause: err}
}
