package gateway

import (
	"bytes"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

type stubConn struct{ net.Conn }

func (stubConn) Write(b []byte) (int, error) { return len(b), nil }
func (stubConn) Close() error                { return nil }
func (stubConn) SetDeadline(time.Time) error { return nil }

// TestOversizedDispatchTerminalizesAndQueueMovesOn is the 2026-10-30
// head-of-line freeze pin. The wire bound carries REAL payloads (vision
// envelopes with images, long coder contexts — live: a 2.09 MB envelope
// against an invented 1 MiB bound blocked the queue for hours), and an
// envelope the wire refuses TERMINALIZES with the typed code instead of
// squatting at the head of the queue. The retired system auto-recovered from
// such jobs; this restores that behavior at the owner.
func TestOversizedDispatchTerminalizesAndQueueMovesOn(t *testing.T) {
	// (a) the bound carries real payloads: a 2 MiB envelope encodes fine.
	bigPayload := json.RawMessage(`"` + string(bytes.Repeat([]byte("x"), 2<<20)) + `"`)
	big := wire.Frame{Seq: 1, Kind: wire.EventDispatched, Payload: bigPayload}
	if _, err := wire.EncodeFrame(big); err != nil {
		t.Fatalf("a 2 MiB envelope must ride the wire (the vision/coder payload class): %v", err)
	}

	// (b) a wire-refused envelope auto-recovers: the job terminalizes with the
	// typed code and the queue moves on (the recovery trigger is the named
	// frame_too_large class, whatever the bound's exact value).
	f := newClearFixture(t)
	f.sl.conn = tooLargeConn{}
	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	_, _, _ = f.q.Dispatch(f.sl)
	j, err := f.q.Get(adm.Job.JobID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if j.Status != queue.StatusError {
		t.Fatalf("job status = %s, want error — an unsendable job must never squat in the queue", j.Status)
	}
	if !bytes.Contains([]byte(j.Error), []byte(wire.CodeDispatchPayloadTooLarge)) {
		t.Fatalf("error = %q, want the typed %s code", j.Error, wire.CodeDispatchPayloadTooLarge)
	}

	// (c) the next job is selectable (no head-of-line block left behind).
	small := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	if small.Error != nil {
		t.Fatalf("admit: %v", small.Error)
	}
	picked, _, _ := f.q.Dispatch(f.sl)
	if picked.JobID != small.Job.JobID {
		t.Fatalf("next dispatch picked %q, want the healthy job %q", picked.JobID, small.Job.JobID)
	}
}

// tooLargeConn answers every write with the wire's frame_too_large class.
type tooLargeConn struct{ net.Conn }

func (tooLargeConn) Write(b []byte) (int, error) {
	return 0, wire.NewWireError("frame_too_large", "injected for the pin", "high")
}
func (tooLargeConn) Close() error                     { return nil }
func (tooLargeConn) SetDeadline(time.Time) error      { return nil }
func (tooLargeConn) SetWriteDeadline(time.Time) error { return nil }
