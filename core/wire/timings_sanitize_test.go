package wire

import (
	"encoding/json"
	"errors"
	"math"
	"net"
	"testing"
	"time"
)

// 2026-10-29 wiring-audit decision (factory fix):
//
//	invariant 1 — impossible telemetry is ADVISORY: Sanitize clamps/drops it
//	so a good completion survives its own bad numbers and the record always
//	passes Validate; and
//	invariant 2 — Send validates before emitting: an event that fails its
//	Validate() is refused with ErrInvalidEvent and NOTHING is written to the
//	wire (never an unencodable frame; never an infinite retry of one).

func TestSanitizeClampsImpossibleTelemetry(t *testing.T) {
	cases := []struct {
		name  string
		in    Timings
		check func(t *testing.T, got Timings, notes []string)
	}{
		{"cached exceeds prompt clamps to prompt",
			Timings{PromptTokens: 10, CachedTokens: 25, GeneratedTokens: 5, KVClassAtStart: KVClassWarm},
			func(t *testing.T, got Timings, notes []string) {
				if got.CachedTokens != 10 || got.PromptTokens != 10 {
					t.Errorf("cached=%d prompt=%d, want cached clamped to prompt", got.CachedTokens, got.PromptTokens)
				}
				if len(notes) == 0 {
					t.Error("clamping must be noted (the caller logs the sanitization)")
				}
			}},
		{"negative counts clamp to zero",
			Timings{PromptTokens: -3, CachedTokens: -1, GeneratedTokens: -7, KVClassAtStart: KVClassUnknown},
			func(t *testing.T, got Timings, notes []string) {
				if got.PromptTokens != 0 || got.CachedTokens != 0 || got.GeneratedTokens != 0 {
					t.Errorf("counts = %d/%d/%d, want all 0", got.PromptTokens, got.CachedTokens, got.GeneratedTokens)
				}
			}},
		{"negative and non-finite floats drop to zero",
			Timings{PromptTokens: 1, KVClassAtStart: KVClassCold, TTFTMs: -5, DecodeTPS: math.NaN(), PrefillTPS: math.Inf(1)},
			func(t *testing.T, got Timings, notes []string) {
				if got.TTFTMs != 0 || got.DecodeTPS != 0 || got.PrefillTPS != 0 {
					t.Errorf("floats = %v/%v/%v, want all 0", got.TTFTMs, got.DecodeTPS, got.PrefillTPS)
				}
			}},
		{"bad kv class reads as unknown",
			Timings{PromptTokens: 1, KVClassAtStart: "warmish"},
			func(t *testing.T, got Timings, notes []string) {
				if got.KVClassAtStart != KVClassUnknown {
					t.Errorf("kv class = %q, want %q", got.KVClassAtStart, KVClassUnknown)
				}
			}},
		{"empty kv class reads as unknown",
			Timings{PromptTokens: 1},
			func(t *testing.T, got Timings, notes []string) {
				if got.KVClassAtStart != KVClassUnknown {
					t.Errorf("kv class = %q, want %q", got.KVClassAtStart, KVClassUnknown)
				}
			}},
		{"a valid record is untouched",
			Timings{PromptTokens: 10, CachedTokens: 5, GeneratedTokens: 7, TTFTMs: 50, KVClassAtStart: KVClassWarm},
			func(t *testing.T, got Timings, notes []string) {
				if len(notes) != 0 {
					t.Errorf("notes = %v, want none for a valid record", notes)
				}
				if got != (Timings{PromptTokens: 10, CachedTokens: 5, GeneratedTokens: 7, TTFTMs: 50, KVClassAtStart: KVClassWarm}) {
					t.Errorf("record mutated: %+v", got)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := c.in
			notes := rec.Sanitize()
			c.check(t, rec, notes)
			if err := rec.Validate(); err != nil {
				t.Fatalf("sanitized record must always pass Validate: %v", err)
			}
		})
	}
}

// TestSanitizeKeepsCompletionSendable is the invariant-1 chain end to end at
// the wire layer: a synthetic completion carrying cached_tokens > prompt_tokens
// (and a negative ttft_ms) sanitizes into a record whose job.result frame
// passes the wire boundary — the completion body survives its bad telemetry
// and the job can terminalize SUCCESS instead of being eaten.
func TestSanitizeKeepsCompletionSendable(t *testing.T) {
	rec := Timings{PromptTokens: 10, CachedTokens: 25, GeneratedTokens: 5, TTFTMs: -5, KVClassAtStart: KVClassWarm}
	notes := rec.Sanitize()
	if len(notes) == 0 {
		t.Fatal("the impossible telemetry must be noted (journal evidence)")
	}
	res := Result{
		JobID:   "job-a",
		Payload: json.RawMessage(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
		At:      1,
		Timings: &rec,
	}
	if err := res.Validate(); err != nil {
		t.Fatalf("completion with sanitized telemetry rejected at the boundary: %v", err)
	}
	if err := validateEvent(res); err != nil {
		t.Fatalf("Send-side validation refused a sanitized completion: %v", err)
	}
}

func TestSendRefusesInvalidEventBeforeTheWire(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	c, err := NewStreamClient(StreamClientOptions{Addr: "test"})
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}
	c.conn = client // the write path is the seam under test

	bad := Result{ // tool_followup without executed_runtime: the boundary's own rejection
		JobID: "job-a", Payload: json.RawMessage(`{"choices":[]}`), ToolFollowup: true, At: 1,
	}
	err = c.Send(bad)
	if !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Send = %v, want ErrInvalidEvent (non-retryable refusal)", err)
	}
	// Nothing may be on the wire (net.Pipe is synchronous: a write would be
	// observable; a read deadline proves silence).
	_ = server.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, rerr := server.Read(make([]byte, 1)); rerr == nil {
		t.Fatal("an invalid event was written to the wire")
	}
}

func TestSendReleaseAllQuiescentStillSends(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	c, err := NewStreamClient(StreamClientOptions{Addr: "test"})
	if err != nil {
		t.Fatalf("NewStreamClient: %v", err)
	}
	c.conn = client

	got := make(chan Frame, 1)
	go func() {
		f, err := ReadFrame(server)
		if err == nil {
			got <- f
		} else {
			got <- Frame{}
		}
	}()
	// The documented release-all (empty capability) must survive send-side
	// validation: the producer and the listener both implement it.
	if err := c.Send(Quiescent{Capability: ""}); err != nil {
		t.Fatalf("release-all quiescent refused: %v", err)
	}
	select {
	case f := <-got:
		if f.Kind != EventQuiescent {
			t.Fatalf("frame kind = %q, want %q", f.Kind, EventQuiescent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("release-all quiescent never reached the wire")
	}
}
