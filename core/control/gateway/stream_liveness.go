package gateway

import (
	"errors"
	"log"
	"net"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// Control side of the D15 stream's liveness (wire/stream.go rule 7,
// wire/streamliveness.go; FINISH_PLAN AU-6, operator ruling R2 2026-11-09:
// keepalive + idle-reset, never a plain read deadline). It runs only on a
// connection whose execution hello announced liveness.
//
// Before it, a peer that stopped sending without closing its socket parked
// serveConn in readLoop forever, and Serve's one-peer guard closed every
// reconnect (docs/WORKSTATE.md, the half-open wedge). Now the read loop's
// bound expires, readLoop closes stop, the serveConn defers clear the accept
// guard and the reported profile truth, and the next peer connects. The
// expiry is a dead stream like any other (rule 5): nothing is released or
// minted by it alone; the reconnect's hello + retransmit recover.

// pinger sends one rule-7 ping every live.Ping until the connection stops. A
// failed write already closed conn (writeFrame), so the reader ends the stream.
func (s *StreamListener) pinger(conn net.Conn, stop chan struct{}) {
	t := time.NewTicker(s.live.Ping)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-s.stop:
			return
		case <-t.C:
			if err := s.writeFrame(conn, wire.PingFrame(s.nextSeq())); err != nil {
				log.Printf("stream_ping_failed err=%v (the stream ends; the peer reconnects)", err)
				return
			}
		}
	}
}

// armIdle bounds the next read by live.Idle (set on the net.Conn, never on
// the bufio.Reader, before every read: a buffered partial frame still needs
// the socket). False means the conn cannot be bounded: the stream is dead.
func (s *StreamListener) armIdle(conn net.Conn) bool {
	if err := conn.SetReadDeadline(time.Now().Add(s.live.Idle)); err != nil {
		log.Printf("stream_idle_bound_failed err=%v (the stream ends)", err)
		return false
	}
	return true
}

// noteReadEnd names an idle expiry in the journal; any other read end (a peer
// restart's EOF, a reset) is the ordinary dead stream and stays quiet.
func (s *StreamListener) noteReadEnd(err error) {
	var idle *wire.IdleExpired
	if errors.As(wire.AsIdleExpiry(err, s.live.Idle), &idle) {
		log.Printf("stream_idle_expired bound=%s (no frame from the execution peer; the stream ends and the accept slot frees)", idle.Bound)
	}
}
