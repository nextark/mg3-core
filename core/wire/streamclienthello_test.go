package wire

import (
	"encoding/json"
	"net"
	"testing"
	"time"
)

// TestStreamClientHelloAnnouncesTheEpoch is review 2026-12-12 rework
// (blocker 2 follow-up): the execution-side hello must carry the process's
// EPOCH. The control's incarnation guard compares a slot.state report's Epoch
// to the live peer's hello epoch (stream_listener.go peerEpoch) — but the
// client's handshake built its hello WITHOUT an Epoch, so in production
// peerEpoch was always "" and the guard was inert. The client's options now
// carry the epoch and the hello announces it.
func TestStreamClientHelloAnnouncesTheEpoch(t *testing.T) {
	t.Parallel()
	c, err := NewStreamClient(StreamClientOptions{Addr: "unused", Epoch: "pid:123:start:456"})
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}
	peer, mine := net.Pipe()
	defer peer.Close()
	defer mine.Close()

	// The peer reads the client's hello, decodes it, then answers with its own
	// hello (the client's handshake requires the peer's first frame to be a
	// hello). The decoded client hello is asserted on.
	helloCh := make(chan HelloPayload, 1)
	go func() {
		f, err := ReadFrame(peer)
		if err != nil {
			helloCh <- HelloPayload{}
			return
		}
		var h HelloPayload
		_ = json.Unmarshal(f.Payload, &h)
		helloCh <- h
		_ = WriteFrame(peer, Frame{Seq: 1, Kind: EventHello, Payload: json.RawMessage(`{"last_seq":0}`)})
	}()

	done := make(chan error, 1)
	go func() { _, err := c.handshake(mine); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handshake hung")
	}

	var h HelloPayload
	select {
	case h = <-helloCh:
	case <-time.After(2 * time.Second):
		t.Fatal("the peer never read the client's hello")
	}
	if h.Epoch != "pid:123:start:456" {
		t.Fatalf("hello epoch = %q, want pid:123:start:456 (the options' epoch must ride the hello)", h.Epoch)
	}
}
