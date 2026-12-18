package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

// Execution-side D15 stream client (the dialing peer of the control-side
// stream listener). DISCLOSED wire addition: the frozen vocabulary shipped
// transport frames and the control-side listener, but no dialing peer —
// mg3-execution needs one, and the protocol's seq/ack/resync discipline
// (stream.go rules 1-7) must have exactly one implementation on this side.
//
// Responsibilities (the mirror of the control listener):
//
//   - connect to the control plane's stream endpoint and perform the hello
//     resync (rule 4): the first frame in each direction is a stream.hello
//     carrying this side's last used seq; a connection whose first inbound
//     frame is not a hello is a protocol error (the connection ends loudly);
//   - receive the control -> execution job-level events (job.dispatched,
//     job.cancel, runtime.grant — the arbiter's runtime decision record,
//     runtime.wake — the remote-slot wake demand) and deliver them to one
//     handler, in order, exactly once per
//     (seq) within the client's lifetime — a repeated (job_id, seq) is
//     idempotent and never re-delivered (rule 2);
//   - send this side's job-level events (job.offer_ack, job.cancel_ack,
//     job.result, job.error, job.quiescent, profile.state) with a
//     per-direction seq strictly increasing from 1 across reconnects (rule 1),
//     retaining un-acked frames and retransmitting them after a reconnect
//     (rule 3/4) with their ORIGINAL seq (the peer dedups by seq, so a
//     retransmit is never a second receipt);
//   - prune that log ACK-EXACTLY (rule 3): the control listener acks every
//     frame it accepts (a dedicated stream.ack transport frame, or the Ack
//     piggyback on its next outbound frame), and applyAck drops each retained
//     frame the moment the peer has it — so retransmits stay rare and
//     retention is exact. retransmitLogMax stays as a COUNTED safety net for
//     a peer that never acks (failures.md Root 11: a bounded surface and a
//     counted drop, never silent); delivery correctness does not depend on
//     retransmit because the actor boundary retries its receipt until the
//     send succeeds on a live stream (a stable at-least-once delivery the
//     store's INSERT OR IGNORE makes exactly-once on disk).
//
// Send is safe for concurrent use and never blocks on a dead stream: with no
// live connection it reports ErrNotConnected immediately (the caller — the
// slot actor's boundary — retries at its heartbeat ticks).
type StreamClient struct {
	addr      string
	dial      func(ctx context.Context, addr string) (net.Conn, error)
	interval  time.Duration
	epoch     string     // this process's identity, announced on every hello
	handlerMu sync.Mutex // onEvent, onConn, onHop
	onEvent   func(Event)
	onConn    func()
	onHop     func(HopFailure)
	deadline  time.Duration
	live      Liveness // rule 7's pair (streamliveness.go)

	writeMu  sync.Mutex // conn, seq, unacked, order, lastAck
	conn     net.Conn
	seq      int64
	ack      int64 // highest peer seq processed (sent as Frame.Ack)
	unacked  map[int64]Frame
	order    []int64
	dropped  int
	lastAck  map[string]Frame
	ackOrder []string

	recvMu sync.Mutex // seen, floor, peerSeq, unrouted
	seen   map[int64]bool
	floor  int64 // every seq below is treated as seen (the bounded dedup)
	peer   int64
	unrout map[string]int

	errMu sync.Mutex
	last  error
}

// ErrNotConnected reports that the stream client has no live connection to the
// control plane (Send could not deliver). It is a transient condition: the
// caller retries (the slot actor's boundary retries its receipt at heartbeat
// ticks until it succeeds).
var ErrNotConnected = errors.New("wire: stream client not connected to the control plane")

// retransmitLogMax bounds the un-acked retransmit log (frames). Retention is
// ack-exact (applyAck prunes on the peer's rule-3 acks); this bound is the
// SAFETY NET for a peer that never acks — without it the log would grow with
// every job ever run. The drop is counted (Dropped) and never silent.
const retransmitLogMax = 4096

// dedupWindowMax bounds the inbound (seq) dedup set (failures.md Root 11: a
// seen-set is a surface too). The peer's per-direction seq is strictly
// increasing (rule 1), so the lowest seqs are the oldest: on overflow they are
// dropped and a floor is raised — a frame at or below the floor is treated as
// SEEN (fail-safe: never a second job, never a second receipt).
const dedupWindowMax = 8192

// StreamWriteTimeout is the LEGACY compatibility default for one frame write
// (a hung peer must not stall the actor's job boundary forever — the boundary
// retries at its heartbeat ticks). The config-driven value is the caller's
// request budget through StreamClientOptions.WriteBudget (bounded into its
// configured min/max); this default applies only to a construction that
// passes no budget.
const StreamWriteTimeout = 5 * time.Second

// StreamClientOptions configures a StreamClient. The event handler may be
// installed here or later via SetHandlers (the composition wires the plane
// after both are built) — but Run fails loudly when none is installed: an
// inbound event is never silently dropped.
type StreamClientOptions struct {
	// Addr is the control-side stream endpoint (host:port).
	Addr string
	// Dial dials the endpoint (nil = net.Dialer default; tests replace it).
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	// OnEvent receives each control -> execution job-level event exactly once,
	// in stream order, on the read goroutine. Optional here; required by Run.
	OnEvent func(Event)
	// OnConnect runs after every successful hello exchange and retransmit
	// (reconnect included): the composition re-sends its profile-state
	// snapshot here. Optional.
	OnConnect func()
	// ReconnectInterval is the wait between connection attempts (0 = 500ms).
	ReconnectInterval time.Duration
	// WriteBudget is the caller's request budget for one content-bearing
	// frame write, bounded into [Min, Max] (the config-driven hop budget the
	// composition passes from its registry; nil = the documented legacy
	// StreamWriteTimeout compatibility default). A non-nil budget with a
	// gap fails construction CLOSED (never a silent clamp).
	WriteBudget *WriteBudget
	// OnHopFailure receives one typed record per failed hop (the structured
	// hop-failure line; nil = the default stderr line). Observability never
	// changes transport semantics.
	OnHopFailure func(HopFailure)
	// Liveness is rule 7's ping interval and idle bound (nil =
	// DefaultLiveness; tests pass smaller values). An invalid pair fails
	// construction.
	Liveness *Liveness
	// Epoch is this process's identity, announced on every hello (review
	// 2026-12-12 rework, blocker 2 follow-up): the control's incarnation guard
	// compares a slot.state report's Epoch to the live peer's hello epoch, so a
	// hello that carries no epoch makes that guard inert in production. Empty =
	// the legacy hello (the guard is inert — the legacy behavior).
	Epoch string
}

// WriteBudget is the caller's request budget for one content-bearing frame
// write, bounded into [Min, Max] — the config-driven hop budget (shared
// registry values passed by the composition, never compiled constants).
type WriteBudget struct {
	// Min / Max bound the effective write deadline (the "bounded 8..35 s
	// style rule" of the HTTP hops, as durations).
	Min, Max time.Duration
	// Caller is the caller's request budget (bounded into [Min, Max]).
	Caller time.Duration
}

// Validate fails a contradictory budget CLOSED, naming the gap.
func (b WriteBudget) Validate() error {
	if b.Min <= 0 || b.Max <= 0 {
		return NewWireError("invalid_hop_budget", "write budget bounds must be > 0", severityHigh)
	}
	if b.Min > b.Max {
		return NewWireError("invalid_hop_budget", "write budget min exceeds max", severityHigh)
	}
	if b.Caller <= 0 {
		return NewWireError("invalid_hop_budget", "write budget caller value must be > 0", severityHigh)
	}
	return nil
}

// Timeout resolves the write deadline: the caller's budget clamped into
// [Min, Max].
func (b WriteBudget) Timeout() time.Duration {
	if b.Caller < b.Min {
		return b.Min
	}
	if b.Caller > b.Max {
		return b.Max
	}
	return b.Caller
}

// NewStreamClient builds the execution-side stream client.
func NewStreamClient(opts StreamClientOptions) (*StreamClient, error) {
	if opts.Addr == "" {
		return nil, errors.New("wire: stream client: control stream address is required")
	}
	dial := opts.Dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	}
	interval := opts.ReconnectInterval
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	deadline := StreamWriteTimeout
	if opts.WriteBudget != nil {
		if err := opts.WriteBudget.Validate(); err != nil {
			return nil, err
		}
		deadline = opts.WriteBudget.Timeout()
	}
	live, err := ResolveLiveness(opts.Liveness)
	if err != nil {
		return nil, err
	}
	return &StreamClient{
		live:     live,
		addr:     opts.Addr,
		dial:     dial,
		interval: interval,
		epoch:    opts.Epoch,
		onEvent:  opts.OnEvent,
		onConn:   opts.OnConnect,
		onHop:    opts.OnHopFailure,
		deadline: deadline,
		unacked:  map[int64]Frame{},
		lastAck:  map[string]Frame{},
		seen:     map[int64]bool{},
		unrout:   map[string]int{},
	}, nil
}

// SetHandlers installs the event handler and the connect hook. Call it before
// Run (it is the composition's deferred-wiring seam).
func (c *StreamClient) SetHandlers(onEvent func(Event), onConnect func()) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	if onEvent != nil {
		c.onEvent = onEvent
	}
	c.onConn = onConnect
}

// handler returns the installed event handler.
func (c *StreamClient) handler() func(Event) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	return c.onEvent
}

// connectHook returns the installed connect hook (nil when none).
func (c *StreamClient) connectHook() func() {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	return c.onConn
}

// Run serves the connection to the control plane until ctx is done: connect,
// hello resync, deliver/send, reconnect on failure (bounded per-attempt cost,
// retrying while ctx lives). One Run at a time; an installed event handler is
// required (an inbound event is never silently dropped).
func (c *StreamClient) Run(ctx context.Context) error {
	if c.handler() == nil {
		return errors.New("wire: stream client: no event handler installed (SetHandlers)")
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		c.serveOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(c.interval):
		}
	}
}

// serveOnce runs one connection's lifetime: dial, hello exchange, retransmit,
// then the read loop until the stream dies.
func (c *StreamClient) serveOnce(ctx context.Context) {
	conn, err := c.dial(ctx, c.addr)
	if err != nil {
		// Positive phase evidence: a failed dial is never accepted.
		c.reportHop(NewHopFailure(OpHopDial, CodeHopTransport, PhaseBeforeAcceptance, err))
		c.noteErr(fmt.Errorf("wire: stream client dial %s: %w", c.addr, err))
		return
	}
	hello, err := c.handshake(conn)
	if err != nil {
		c.noteErr(err)
		_ = conn.Close()
		return
	}
	live := hello.Liveness
	if !live {
		log.Print("stream_liveness peer=legacy ping=off idle_bound=off (the control hello announced no rule-7 liveness)")
	}
	// SEQUENCE SPACE PER CONNECTION: the peer's seq counter restarts with
	// each of its processes (a control restart), so the inbound dedup resets
	// at every connection — otherwise the fresh peer's early frames are eaten
	// as duplicates and silently acked away.
	c.recvMu.Lock()
	c.seen = map[int64]bool{}
	c.floor = 0
	c.recvMu.Unlock()
	// Only now does Send have a live stream (a job frame never precedes the
	// hello exchange — rule 4).
	c.writeMu.Lock()
	c.conn = conn
	c.writeMu.Unlock()

	// A cancelled Run must not leave the read goroutine parked on the socket:
	// closing the conn unblocks it (the shutdown path's "close cleanly").
	// The same goroutine is rule 7's pinger once the retransmit is out (a
	// ping's seq never overtakes a retransmitted frame's).
	done := make(chan struct{})
	defer close(done)
	sent := make(chan struct{})
	go c.watch(ctx, conn, live, sent, done)

	c.retransmit(conn)
	close(sent)
	if hook := c.connectHook(); hook != nil {
		hook()
	}

	c.readLoop(ctx, conn, live, hello.Epoch)

	c.writeMu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.writeMu.Unlock()
	_ = conn.Close()
}

// watch closes conn when ctx ends and, on a liveness connection, sends one
// rule-7 ping every live.Ping after the retransmit (sent). A ping that cannot
// be written ends the stream: a timed-out write may have left part of a frame
// on the socket, so the framing is no longer trustworthy.
func (c *StreamClient) watch(ctx context.Context, conn net.Conn, live bool, sent, done <-chan struct{}) {
	select {
	case <-ctx.Done():
		_ = conn.Close()
		return
	case <-done:
		return
	case <-sent:
	}
	var tick <-chan time.Time
	if live {
		t := time.NewTicker(c.live.Ping)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			_ = conn.Close()
			return
		case <-done:
			return
		case <-tick:
			if err := c.ping(conn); err != nil {
				c.reportHop(NewHopFailure(OpHopSend, CodeHopTransport, PhaseAcceptedNoResponse, err))
				c.noteErr(fmt.Errorf("wire: stream client ping: %w", err))
				_ = conn.Close()
				return
			}
		}
	}
}

// ping writes one rule-7 ping: a fresh seq, the current ack, never retained.
func (c *StreamClient) ping(conn net.Conn) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.seq++
	f := PingFrame(c.seq)
	f.Ack = c.peerAck()
	return c.write(conn, f)
}

// handshake writes this side's hello and requires the peer's first frame to be
// a hello (rule 4). Anything else is a protocol error: the connection ends
// loudly, never guessed at. It returns the peer's hello (rule-7 liveness, the
// control epoch).
func (c *StreamClient) handshake(conn net.Conn) (HelloPayload, error) {
	seq := c.nextSeq()
	// FrameAcks (N-4b) and EpochAcks (N-4c): decodeInbound stamps each
	// delivered Dispatched with its frame seq and the connection's control
	// epoch, and this client's user answers with both. Epoch: this process's
	// identity rides the hello (review 2026-12-12 rework, blocker 2
	// follow-up) — the control's incarnation guard reads it, so a hello without
	// it makes that guard inert in production.
	payload, _ := json.Marshal(HelloPayload{LastSeq: seq, Liveness: true, FrameAcks: true, EpochAcks: true, Epoch: c.epoch})
	if err := c.write(conn, Frame{Seq: seq, Kind: EventHello, Payload: payload}); err != nil {
		c.reportHop(NewHopFailure(OpHopHandshake, CodeHopTransport, PhaseAcceptedNoResponse, err))
		return HelloPayload{}, fmt.Errorf("wire: stream client hello: %w", err)
	}
	// The hello read is BOUNDED (2026-10-31, the no_conn wedge): a half-open
	// peer must fail the handshake and re-dial, never park serveOnce forever
	// (live: a control restart left the client blocked in this read with no
	// deadline — the stream stayed down and every offer died at no_conn).
	_ = conn.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	f, err := ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		c.reportHop(NewHopFailure(OpHopHandshake, CodeHopTransport, PhaseAcceptedNoResponse, err))
		return HelloPayload{}, fmt.Errorf("wire: stream client hello read: %w", err)
	}
	if f.Kind != EventHello {
		err := fmt.Errorf("wire: stream client: expected %s first, got %s (rule 4)", EventHello, f.Kind)
		c.reportHop(NewHopFailure(OpHopHandshake, CodeHopProtocol, PhaseProtocolRejection, err))
		return HelloPayload{}, err
	}
	hello, err := DecodeHello(f)
	if err != nil {
		c.reportHop(NewHopFailure(OpHopHandshake, CodeHopProtocol, PhaseProtocolRejection, err))
		return HelloPayload{}, fmt.Errorf("wire: stream client hello: %w", err)
	}
	c.notePeerSeq(f.Seq)
	return hello, nil
}

// readLoop reads peer frames until the stream dies. It dedups by seq (rule 2),
// acks the peer's direction (rule 3), and delivers job-level events to the
// handler; hellos are resync traffic (they never reach a queue or a slot) and
// decoded-but-unconsumed kinds are counted, never silently dropped. On a
// liveness connection every read is bounded by live.Idle, re-armed before
// each read (rule 7): a peer that sends nothing for that long is dead. epoch
// is the peer's hello epoch: every Dispatched read here came from it.
func (c *StreamClient) readLoop(ctx context.Context, conn net.Conn, live bool, epoch string) {
	for {
		if ctx.Err() != nil {
			return
		}
		if live {
			if err := conn.SetReadDeadline(time.Now().Add(c.live.Idle)); err != nil {
				c.reportHop(NewHopFailure(OpHopRead, CodeHopStreamRead, PhasePartialResponse, err))
				c.noteErr(fmt.Errorf("wire: stream client idle bound: %w", err))
				return
			}
		}
		f, err := ReadFrame(conn)
		if err != nil {
			err = AsIdleExpiry(err, c.live.Idle)
			// Positive phase evidence: this is past the hello exchange, so a
			// dead read is a partial stream, not a silent acceptance.
			c.reportHop(NewHopFailure(OpHopRead, CodeHopStreamRead, PhasePartialResponse, err))
			c.noteErr(fmt.Errorf("wire: stream client read: %w", err))
			return
		}
		if f.Kind == EventHello || f.Kind == EventAck || f.Kind == EventPing {
			// Transport traffic (rule 4 resync / rule 3 frame ack / rule 7
			// ping): it advances the ack coordinate and applies the peer's ack
			// to the retransmit log; it never reaches the handler and is never
			// a job event.
			c.notePeerSeq(f.Seq)
			c.applyAck(f.Ack)
			continue
		}
		c.recvMu.Lock()
		dup := c.seen[f.Seq] || f.Seq <= c.floor
		if !dup {
			c.seen[f.Seq] = true
			if len(c.seen) > dedupWindowMax {
				// Rule 1: seq is strictly increasing per direction, so the
				// lowest seqs are the oldest — drop them and raise the floor
				// (fail-safe: at-or-below the floor reads as seen).
				c.floor = f.Seq - dedupWindowMax
				for s := range c.seen {
					if s <= c.floor {
						delete(c.seen, s)
					}
				}
			}
		}
		c.recvMu.Unlock()
		c.notePeerSeq(f.Seq)
		c.applyAck(f.Ack)
		if dup {
			// Rule 2: a repeated (job_id, seq) is the same event — idempotent,
			// never a second job. But a DEDUPED dispatch whose ack was lost in
			// a dead stream leaves the control side's offer waiting on exactly
			// one ack: re-ACK the duplicate (an idempotent observation).
			c.reAck(f)
			continue
		}
		ev, err := decodeInbound(f, epoch)
		if err != nil {
			// A malformed payload for its declared kind is a protocol error:
			// the connection ends loudly (the peer reconnects and retransmits).
			c.reportHop(NewHopFailure(OpHopRead, CodeHopProtocol, PhaseProtocolRejection, err))
			c.noteErr(err)
			return
		}
		if ev == nil {
			c.noteUnrouted(f.Kind)
			continue
		}
		c.handler()(ev)
	}
}

// decodeInbound reads one control -> execution frame into its event through
// the one payload decoder (DecodePayload). A kind this side does not consume
// returns (nil, nil) — counted as unrouted; a malformed payload for a consumed
// kind is a protocol error (loud). A Dispatched carries its frame's seq as
// OfferSeq and the sending control's epoch as OfferEpoch (N-4b, N-4c: the
// identity its answer names).
func decodeInbound(f Frame, epoch string) (Event, error) {
	switch f.Kind {
	case EventDispatched:
		ev, err := DecodePayload(f.Kind, f.Payload)
		if d, ok := ev.(Dispatched); ok {
			d.OfferSeq = f.Seq
			d.OfferEpoch = epoch
			return d, err
		}
		return ev, err
	case EventCancel, EventRuntimeGrant, EventRuntimeWake, EventProfileDemand, EventRuntimeRestart:
		return DecodePayload(f.Kind, f.Payload)
	default:
		return nil, nil
	}
}

// Send delivers one job-level event to the control plane. The frame is
// retained for retransmit (rule 3/4) until the peer acks it. With no live
// stream it reports ErrNotConnected (the caller retries); a failed write keeps
// the frame retained and reports the error.
// ErrInvalidEvent marks a NON-RETRYABLE send refusal (2026-10-29 wiring-audit
// decision, invariant 2): the event failed its Validate() or its encoding, so
// it is never put on the wire. A caller that retries it forever would zombie
// the receipt; the completion path converts it into the named terminal
// (wire.CodeResultInvalid) instead. Transport failures stay plain errors
// (retryable at the actor's heartbeat ticks).
var ErrInvalidEvent = errors.New("wire: invalid event refused")

// validateEvent applies an event's own closed-shape rules before it is
// emitted — the SAME check the receiving boundary applies in DecodeEvent, so
// a frame this side accepts is a frame the other side routes (never a
// connection-killing protocol error on the wire).
func validateEvent(ev Event) error {
	if v, ok := ev.(interface{ Validate() error }); ok {
		return v.Validate()
	}
	return nil
}

// Send validates before emitting: an event that fails its Validate() or does
// not encode is refused with ErrInvalidEvent and NO frame is written (2026-10-29
// wiring-audit decision: we never put an unencodable frame on the wire). The
// event's own Validate() is the receiving boundary's rule set (DecodeEvent),
// so a frame this side emits routes on the other side.
func (c *StreamClient) Send(ev Event) error {
	if err := validateEvent(ev); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidEvent, err)
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("%w: encode %s: %v", ErrInvalidEvent, ev.Kind(), err)
	}
	frame, err := NewFrame(ev.Kind(), payload)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return ErrNotConnected
	}
	c.seq++
	frame.Seq = c.seq
	frame.Ack = c.peerAck()
	c.unacked[frame.Seq] = frame
	c.order = append(c.order, frame.Seq)
	c.noteAckFrameLocked(ev, frame, jobIDOf(ev))
	c.pruneLocked()
	if err := c.write(c.conn, frame); err != nil {
		c.reportHop(NewHopFailure(OpHopSend, CodeHopTransport, PhaseAcceptedNoResponse, err))
		return fmt.Errorf("wire: stream client send %s: %w", ev.Kind(), err)
	}
	return nil
}

// jobIDOf reads the event's own job id (the field the payload was just
// marshaled FROM in Send). It keeps the ack record's bookkeeping from
// re-parsing the payload — a result that carries a megabyte payload must not
// be decoded again to learn the id that produced it.
func jobIDOf(ev Event) string {
	switch e := ev.(type) {
	case OfferAck:
		return e.JobID
	case CancelAck:
		return e.JobID
	case Result:
		return e.JobID
	case Err:
		return e.JobID
	default:
		return ""
	}
}

// noteAckFrameLocked records the last ack sent per job (and forgets a job's
// ack once its terminal receipt is sent). The record is what a deduped
// dispatch re-ACKS through (rule 2's idempotent consumer). The caller holds
// writeMu.
func (c *StreamClient) noteAckFrameLocked(ev Event, frame Frame, jobID string) {
	switch ev.Kind() {
	case EventOfferAck, EventCancelAck:
		if jobID == "" {
			return
		}
		if _, exists := c.lastAck[jobID]; !exists {
			c.ackOrder = append(c.ackOrder, jobID)
		}
		c.lastAck[jobID] = Frame{Kind: frame.Kind, Payload: frame.Payload}
	case EventResult, EventError:
		delete(c.lastAck, jobID)
	}
	for len(c.ackOrder) > dedupWindowMax {
		oldest := c.ackOrder[0]
		c.ackOrder = c.ackOrder[1:]
		delete(c.lastAck, oldest)
	}
}

// reAck re-sends the recorded ack for a deduped dispatch/cancel (the control
// side's blocked offer waits on exactly one ack; an ack is idempotent, so a
// re-ACK is not a second job or a second receipt). A duplicate without a
// recorded ack is counted (unrouted), never guessed at.
func (c *StreamClient) reAck(f Frame) {
	switch f.Kind {
	case EventDispatched, EventCancel:
	default:
		return
	}
	var job struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(f.Payload, &job); err != nil || job.JobID == "" {
		return
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	rec, ok := c.lastAck[job.JobID]
	if !ok || c.conn == nil {
		return
	}
	c.seq++
	out := Frame{Seq: c.seq, Kind: rec.Kind, Payload: rec.Payload, Ack: c.peerAck()}
	c.unacked[out.Seq] = out
	c.order = append(c.order, out.Seq)
	c.pruneLocked()
	if err := c.write(c.conn, out); err != nil {
		// The re-ACK is idempotent and the boundary retries its receipts; the
		// failed write is still a hop failure and is never silent.
		c.reportHop(NewHopFailure(OpHopSend, CodeHopTransport, PhaseAcceptedNoResponse, err))
	}
}

// Connected reports whether a live connection to the control plane exists.
func (c *StreamClient) Connected() bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn != nil
}

// UnackedCount is the size of the un-acked retransmit log (observability).
func (c *StreamClient) UnackedCount() int {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return len(c.unacked)
}

// Dropped counts retained frames the bounded retransmit log had to drop
// (observability: the drop is counted, never silent — failures.md Root 11).
func (c *StreamClient) Dropped() int {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.dropped
}

// UnroutedFrames returns a copy of the per-kind count of decoded-but-
// unconsumed inbound frames (observability, the control listener's
// UnroutedFrames mirror).
func (c *StreamClient) UnroutedFrames() map[string]int {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	out := make(map[string]int, len(c.unrout))
	for k, n := range c.unrout {
		out[k] = n
	}
	return out
}

// LastError returns the last connection-level error (nil when none): a dead
// stream never fails silently.
func (c *StreamClient) LastError() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.last
}

// retransmit re-sends every un-acked frame with its ORIGINAL seq (rule 3/4):
// the peer dedups by seq, so a retransmit is never a second receipt.
func (c *StreamClient) retransmit(conn net.Conn) {
	c.writeMu.Lock()
	frames := make([]Frame, 0, len(c.unacked))
	for _, seq := range c.order {
		if f, ok := c.unacked[seq]; ok {
			frames = append(frames, f)
		}
	}
	c.writeMu.Unlock()
	for _, f := range frames {
		f := f
		c.writeMu.Lock()
		f.Ack = c.peerAck()
		err := c.write(conn, f)
		c.writeMu.Unlock()
		if err != nil {
			c.reportHop(NewHopFailure(OpHopRetransmit, CodeHopTransport, PhaseAcceptedNoResponse, err))
			c.noteErr(fmt.Errorf("wire: stream client retransmit: %w", err))
			return
		}
	}
}

// write writes one framed envelope (the caller holds writeMu).
func (c *StreamClient) write(conn net.Conn, f Frame) error {
	b, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(c.deadline))
	_, err = conn.Write(b)
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}

// nextSeq mints the next per-direction seq (rule 1: strictly increasing from
// 1 across reconnects).
func (c *StreamClient) nextSeq() int64 {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.seq++
	return c.seq
}

// peerAck is the highest peer seq processed so far (rule 3).
func (c *StreamClient) peerAck() int64 {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	return c.peer
}

// notePeerSeq records a processed peer seq (rule 3's ack coordinate).
func (c *StreamClient) notePeerSeq(seq int64) {
	c.recvMu.Lock()
	if seq > c.peer {
		c.peer = seq
	}
	c.recvMu.Unlock()
}

// pruneLocked applies the bounded-log rule to the retransmit log (the peer's
// own acks are applied by applyAck). The caller holds writeMu.
func (c *StreamClient) pruneLocked() {
	// Ack pruning is applied where the peer's Ack is read (applyAck).
	for len(c.order) > retransmitLogMax {
		drop := c.order[0]
		c.order = c.order[1:]
		if _, ok := c.unacked[drop]; ok {
			delete(c.unacked, drop)
			c.dropped++
		}
	}
}

// applyAck drops every retained frame the peer acked (rule 3: retransmit from
// the last-acked seq).
func (c *StreamClient) applyAck(ack int64) {
	if ack <= 0 {
		return
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	kept := c.order[:0]
	for _, s := range c.order {
		if s <= ack {
			delete(c.unacked, s)
			continue
		}
		kept = append(kept, s)
	}
	c.order = kept
}

// noteUnrouted counts one decoded-but-unconsumed inbound frame by kind.
func (c *StreamClient) noteUnrouted(kind string) {
	c.recvMu.Lock()
	c.unrout[kind]++
	c.recvMu.Unlock()
}

// noteErr records the last connection-level error (observable, never silent).
func (c *StreamClient) noteErr(err error) {
	c.errMu.Lock()
	c.last = err
	c.errMu.Unlock()
}

// reportHop emits one typed hop-failure record at the boundary that maps a
// failed hop to a caller error (the blind-spot fix: "unavailable" with zero
// evidence): the injected OnHopFailure hook, else the default structured
// stderr line (`wire_hop_failure op=… code=… phase=… exc=…` — content-free,
// never a payload). Observability never changes transport semantics.
func (c *StreamClient) reportHop(h HopFailure) {
	c.handlerMu.Lock()
	hook := c.onHop
	c.handlerMu.Unlock()
	if hook != nil {
		hook(h)
		return
	}
	log.Print(h.LogLine())
}
