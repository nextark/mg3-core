package wire

import (
	"encoding/json"
	"testing"
)

// Every event kind this package can decode on the boundary (DecodeEvent) must
// also be a kind the frame constructor admits (NewFrame): a kind missing from
// the frame registry never leaves its sender — the stream client builds every
// frame through NewFrame and a fire-and-forget sender drops the error. That
// is how job.chunk, decodable since the live-delta layer landed, silently
// never carried a single delta (2026-11-02: the coder saw keepalives and the
// whole answer at the end while the execution plane believed it streamed).
func TestEveryDecodableEventKindIsAFrameKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{
		EventDispatched, EventCancel, EventCancelAck, EventOfferAck, EventChunk,
		EventProgress, EventResult, EventError, EventQuiescent, EventProfileState,
		EventRuntimeGrant, EventRuntimeWake, EventProfileDemand, EventHello, EventAck, EventPing,
	} {
		if _, err := NewFrame(kind, json.RawMessage(`{}`)); err != nil {
			t.Errorf("NewFrame(%q) = %v, want the kind admitted (it is a decodable boundary event)", kind, err)
		}
	}
}

// A chunk frame round-trips the wire: what the execution plane's stream client
// writes is what the control plane's listener decodes.
func TestChunkFrameRoundTrips(t *testing.T) {
	t.Parallel()
	payload, _ := json.Marshal(Chunk{JobID: "job-1", Delta: `{"content":"po"}`, At: 1.5})
	f, err := NewFrame(EventChunk, payload)
	if err != nil {
		t.Fatalf("NewFrame(job.chunk): %v", err)
	}
	f.Seq = 1
	b, err := EncodeFrame(f)
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}
	got, err := DecodeFrame(b)
	if err != nil {
		t.Fatalf("DecodeFrame: %v", err)
	}
	ev, err := DecodeEvent(append(append([]byte(`{"kind":"`+got.Kind+`",`), got.Payload[1:len(got.Payload)-1]...), '}'))
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	c, ok := ev.(Chunk)
	if !ok || c.JobID != "job-1" || c.Delta != `{"content":"po"}` {
		t.Fatalf("decoded chunk = %#v, want the sent chunk", ev)
	}
}
