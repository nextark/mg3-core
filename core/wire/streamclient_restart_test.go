package wire

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// TestStreamClientDeliversRuntimeRestart exercises the EXECUTION side's inbound
// receive path for the config-driven resident restart demand. A live window
// exposed the defect this pins: decodeInbound consumed only
// Dispatched/Cancel/RuntimeGrant/RuntimeWake/ProfileDemand, so a
// runtime.restart frame hit the default branch, was counted unrouted, and the
// handler NEVER saw it — Manager.Restart never ran and the restart demand died
// on the wire while the arbiter's window stood. The restart tests covered the
// verb, the gate and the route, but not this receive half; a test that validated
// its own assumptions. This drives the REAL readLoop (not just the decoder) so
// the wiring the defect lived in is what is exercised. Mutation: removing
// EventRuntimeRestart from decodeInbound's consumed set makes the delivered-
// event assertion fail (the event lands in the unrouted ledger).
func TestStreamClientDeliversRuntimeRestart(t *testing.T) {
	t.Parallel()
	c, err := NewStreamClient(StreamClientOptions{Addr: "unused", Epoch: "pid:1:start:1"})
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}

	got := make(chan Event, 1)
	c.SetHandlers(func(ev Event) { got <- ev }, nil)

	peer, mine := net.Pipe()
	defer peer.Close()
	defer mine.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.readLoop(ctx, mine, false, "pid:1:start:1")

	demand := RuntimeRestart{
		Entry: "card-GPU-11111111-2222-3333-4444-555555555555",
		Unit:  "mg3-llm-model-medium-27b.service",
		Epoch: 1797523383,
	}
	body, err := json.Marshal(demand)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := WriteFrame(peer, Frame{Seq: 1, Kind: EventRuntimeRestart, Payload: body}); err != nil {
		t.Fatalf("write restart frame: %v", err)
	}

	select {
	case ev := <-got:
		rr, ok := ev.(RuntimeRestart)
		if !ok {
			t.Fatalf("handler got %T, want wire.RuntimeRestart", ev)
		}
		if rr.Entry != demand.Entry || rr.Unit != demand.Unit || rr.Epoch != demand.Epoch {
			t.Fatalf("delivered %+v, want %+v", rr, demand)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the runtime.restart demand never reached the handler " +
			"(decodeInbound must consume EventRuntimeRestart; it was silently unrouted)")
	}

	// The demand must NOT also be counted unrouted (the defect's silent-drop
	// signature). A delivered frame is consumed, never ledgered.
	c.recvMu.Lock()
	unrouted := c.unrout[EventRuntimeRestart]
	c.recvMu.Unlock()
	if unrouted != 0 {
		t.Fatalf("runtime.restart counted unrouted %d times, want 0 (a delivered frame is consumed)", unrouted)
	}
}
