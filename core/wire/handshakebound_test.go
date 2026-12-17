package wire

import (
	"net"
	"testing"
	"time"
)

// TestHandshakeIsBoundedByTheDeadline is the 2026-10-31 no_conn wedge pin: a
// half-open peer (a socket that accepts and never speaks) must FAIL the hello
// exchange within the bound and let the retry loop re-dial — never park the
// stream client forever. Live: a control restart left the client blocked in
// the hello read with no deadline; the stream stayed down and every dispatch
// offer died at branch=no_conn.
func TestHandshakeIsBoundedByTheDeadline(t *testing.T) {
	old := HandshakeTimeout
	HandshakeTimeout = 300 * time.Millisecond
	defer func() { HandshakeTimeout = old }()

	c := &StreamClient{}
	peer, mine := net.Pipe()
	defer peer.Close()
	defer mine.Close()
	// The peer never writes: only the deadline can end this.
	done := make(chan error, 1)
	go func() { _, err := c.handshake(mine); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a silent peer must fail the handshake, not succeed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the handshake hung past its bound — the no_conn wedge class")
	}
}
