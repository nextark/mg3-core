//go:build !race

// The allocation pins measure testing.AllocsPerRun absolute counts, and the
// race detector shifts them (the shadow memory adds its own allocations: 15
// -> 22 for the Send pin, old and new nearly converging). core/wire's
// mandated run is the plain go test (§3: -race is
// required only under core/control), so the pins run there and skip cleanly
// under -race rather than asserting a mode-dependent absolute.

package wire

import (
	"bytes"
	"encoding/json"
	"net"
	"testing"
)

//  / W10 counting pin : the D15 frame codec
// decodes the bytes it just read, once. ReadFrame of a 2.4 MB frame (the
// size the live host carries for a vision job.result —
// §5.1) is the unit of work. The pin is an
// allocation COUNT, never a time: the pre-change code re-built the framed
// buffer (length prefix + body) and had DecodeFrame re-parse the length,
// re-check the size, and re-scan the payload's JSON validity that the
// envelope's own unmarshal had already proven — 8 allocations under
// testing.AllocsPerRun. The codec now decodes the body in the buffer it
// read, once: 6.

const zzPinPayloadKB = 2_400 // the live job.result size (KB), §5.1

func zzPinPayload() json.RawMessage {
	big := make([]byte, zzPinPayloadKB*1024)
	for i := range big {
		big[i] = 'a'
	}
	return json.RawMessage(`{"job_id":"j1","payload":{"data":"` + string(big) + `"},"at":1}`)
}

func TestReadFrameAllocationPin(t *testing.T) {
	// Serial: testing.AllocsPerRun is not parallel-safe (it needs a quiet
	// allocation window to measure against the GC).
	f := Frame{Seq: 1, Kind: EventResult, Payload: zzPinPayload()}
	enc, err := EncodeFrame(f)
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}
	n := testing.AllocsPerRun(20, func() {
		if _, err := ReadFrame(bytes.NewReader(enc)); err != nil {
			t.Fatal(err)
		}
	})
	// Fails on the old code (8: the re-built buffer, the re-parsed length,
	// the re-scanned payload validity). One decode of one read: 6.
	if n > 7 {
		t.Fatalf("ReadFrame made %.0f allocs for one 2.4 MB frame; the codec decodes the body it read once (6, the old code rebuilt the frame and re-parsed it: 8)", n)
	}
}

//  / W10 counting pin: Send's ack-record bookkeeping read the job id back
// OUT of the payload the same call had just marshaled (a full re-parse of a
// 2.4 MB payload, ~1.54 ms, and extra allocations under AllocsPerRun — 17-20
// for the Send, 15 after). jobIDOf reads the event's own field (the value the
// payload was just encoded FROM): 15.
func TestSendAllocationPin(t *testing.T) {
	// Serial, like TestReadFrameAllocationPin (AllocsPerRun is not
	// parallel-safe); net.Pipe is synchronous, so the drain loop is a plain
	// read with no shared fixtures.
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	c, err := NewStreamClient(StreamClientOptions{Addr: "test"})
	if err != nil {
		t.Fatal(err)
	}
	c.conn = client // the write path is the seam under test (the Send-refuser tests do the same)
	go func() {
		for {
			if _, err := ReadFrame(server); err != nil {
				return
			}
		}
	}()
	res := Result{JobID: "j1", Payload: zzPinPayload(), At: 1}
	n := testing.AllocsPerRun(20, func() {
		if err := c.Send(res); err != nil {
			t.Fatal(err)
		}
	})
	// Fails on the old code (17-20 under AllocsPerRun: the payload re-parsed
	// for its own job id, the parse's own allocations riding on top).
	if n > 16 {
		t.Fatalf("Send made %.0f allocs for one 2.4 MB result; the bookkeeping reads the event's own job id (15, the old code re-parsed the payload for it: 17-20)", n)
	}
}
