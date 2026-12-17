package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// Stream liveness (stream.go rule 7; FINISH_PLAN AU-6, operator ruling R2
// 2026-11-09: "keepalive + idle-reset, NOT a plain read deadline").
//
// The stream is loopback TCP, so a dead peer PROCESS gets an immediate RST.
// What is left is a peer the kernel still answers for but that stopped
// sending (SIGSTOP, a swap or cgroup stall, a wedged process): TCP keepalive
// cannot see it, and it used to park the listener's serveConn, whose accept
// guard then refused every reconnect. A fixed read deadline was rejected: a
// healthy thinking turn can be silent on the stream for many minutes, and
// queued work waits in the durable queue, not on this connection. Pings
// separate "quiet" from "gone".
//
// What it detects: a peer that stops sending anything. What it does not: a
// peer whose reader alone is wedged while its pinger runs — the job-level
// bounds (the listener's offer-ack bound) own that.
//
// Mixed versions: a side runs liveness on a connection only when the peer's
// hello announces it (HelloPayload.Liveness). A peer from before rule 7's
// senders never announces, so it is neither pinged nor bounded, and either
// end can be deployed or rolled back alone.

// PingInterval is how often each side sends one stream.ping on a connection
// whose peer announced liveness.
const PingInterval = 20 * time.Second

// IdleBound bounds every read on a connection whose peer announced liveness,
// re-armed before each read, so any inbound frame (ping, ack, hello, job
// frame) resets it: 90/20 is 4.5 missed pings before the stream is declared
// dead. The listener also bounds each frame write by it: a peer that cannot
// drain one frame within IdleBound is not live.
const IdleBound = 90 * time.Second

// Liveness is one connection's rule-7 pair. Production uses
// DefaultLiveness; tests pass smaller values through the stream options.
type Liveness struct {
	Ping time.Duration // the send interval
	Idle time.Duration // the per-read bound
}

// DefaultLiveness is the contract's pair (PingInterval, IdleBound).
func DefaultLiveness() Liveness { return Liveness{Ping: PingInterval, Idle: IdleBound} }

// Validate fails a pair that would expire healthy quiet streams.
func (l Liveness) Validate() error {
	if l.Ping <= 0 || l.Idle <= 0 {
		return NewWireError("invalid_liveness", "ping interval and idle bound must be > 0", severityHigh)
	}
	if l.Idle <= l.Ping {
		return NewWireError("invalid_liveness", "idle bound must exceed the ping interval", severityHigh)
	}
	return nil
}

// ResolveLiveness is the options rule both stream ends share: nil is the
// contract's pair, anything else must validate.
func ResolveLiveness(l *Liveness) (Liveness, error) {
	if l == nil {
		return DefaultLiveness(), nil
	}
	return *l, l.Validate()
}

// PingFrame is one rule-7 ping for seq (the sender stamps its ack).
func PingFrame(seq int64) Frame {
	return Frame{Seq: seq, Kind: EventPing, Payload: json.RawMessage(`{}`)}
}

// IdleExpired is the typed error of an idle-bound expiry: the peer sent
// nothing for Bound. The hop line names it (exc=*wire.IdleExpired), so an
// expiry reads apart from a peer restart (exc=*wire.WireError).
type IdleExpired struct {
	Bound time.Duration
	Cause error
}

func (e *IdleExpired) Error() string {
	return fmt.Sprintf("stream idle for %s (no frame from the peer): %v", e.Bound, e.Cause)
}

func (e *IdleExpired) Unwrap() error { return e.Cause }

// AsIdleExpiry returns err as an IdleExpired when it is a read deadline
// expiry, else err unchanged.
func AsIdleExpiry(err error, bound time.Duration) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return &IdleExpired{Bound: bound, Cause: err}
	}
	return err
}
