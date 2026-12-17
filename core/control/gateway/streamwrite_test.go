package gateway

// The CLOSE-WAIT fd leak contract (2026-11-02): a stream WRITE failure means
// the caller is gone or its socket is wedged and must end the wait exactly as
// waitClientGone — a handler must never stay alive on a dead connection. The
// old code swallowed every write error (io.WriteString _, _) and a vanished
// client's full socket buffer blocked a write inside awaitTerminal's select
// case forever, starving even the wait deadline: one leaked fd per client
// until "accept4: too many open files" killed the listener.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// errWriter fails every write — the vanished-client shape.
type errWriter struct{ http.ResponseWriter }

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("pipe dead") }

// TestAwaitTerminalTreatsBeatWriteFailureAsClientGone: a keepalive write
// failure ends the wait promptly as waitClientGone.
func TestAwaitTerminalTreatsBeatWriteFailureAsClientGone(t *testing.T) {
	t.Parallel()
	gs, err := openGenStore(t.TempDir() + "/gen.sqlite3")
	if err != nil {
		t.Fatalf("openGenStore: %v", err)
	}
	s := &Server{gen: gs}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(context.Background())
	start := time.Now()
	_, out := s.awaitTerminal(r, "gen-absent", func() error { return errors.New("pipe dead") }, nil)
	if out != waitClientGone {
		t.Fatalf("beat write failure: outcome=%v, want waitClientGone", out)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("beat write failure took %v to end the wait — the handler lingered", elapsed)
	}
}

// TestAwaitTerminalTreatsChunkWriteFailureAsClientGone: the same contract for
// the live-delta path.
func TestAwaitTerminalTreatsChunkWriteFailureAsClientGone(t *testing.T) {
	t.Parallel()
	gs, err := openGenStore(t.TempDir() + "/gen3.sqlite3")
	if err != nil {
		t.Fatalf("openGenStore: %v", err)
	}
	s := &Server{gen: gs}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		liveChunks.pub("gen-absent-2", "delta")
	}()
	_, out := s.awaitTerminal(r, "gen-absent-2", nil, func(string) error { return errors.New("pipe dead") })
	if out != waitClientGone {
		t.Fatalf("chunk write failure: outcome=%v, want waitClientGone", out)
	}
}

// TestSSEWritersSurfaceWriteErrors: none of the stream writers may swallow a
// write error again (the original leak's silent half).
func TestSSEWritersSurfaceWriteErrors(t *testing.T) {
	t.Parallel()
	w := errWriter{}
	if err := writeSSEKeepalive(w, "g"); err == nil {
		t.Fatal("writeSSEKeepalive swallowed a write error")
	}
	if err := writeSSERole(w, "g"); err == nil {
		t.Fatal("writeSSERole swallowed a write error")
	}
	if err := writeSSEDelta(w, "g", "x"); err == nil {
		t.Fatal("writeSSEDelta swallowed a write error")
	}
	if err := writeSSEFinish(w, "g", chatCompletion{}, nil); err == nil {
		t.Fatal("writeSSEFinish swallowed a write error")
	}
}

// TestLiveFinishCarriesUsageAndFinishReason: the chunk that closes a LIVE
// stream is the completion's tail — finish_reason and usage — not a bare
// "stop". A context meter (OpenCode's footer) reads usage from it; a live
// turn that ends without usage leaves the meter blank (2026-11-02).
func TestLiveFinishCarriesUsageAndFinishReason(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	comp := chatCompletion{
		ID: "ignored", Created: 1700000000, Model: "card-a-q6",
		Choices: []chatCompletionChoice{{FinishReason: "tool_calls"}},
		Usage:   chatUsage{PromptTokens: 74188, CompletionTokens: 4310, TotalTokens: 78498},
	}
	if err := writeSSEFinish(&sb, "gen-1", comp, nil); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	if !strings.HasSuffix(out, "\n\ndata: [DONE]\n\n") {
		t.Fatalf("stream not closed with [DONE]: %q", out)
	}
	var tail map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(strings.SplitN(out, "\n\n", 2)[0], "data: ")), &tail); err != nil {
		t.Fatalf("tail is not JSON: %v", err)
	}
	if tail["id"] != "gen-1" || tail["model"] != "card-a-q6" {
		t.Errorf("tail identity = %v / %v", tail["id"], tail["model"])
	}
	choice := tail["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason = %v, want the completion's tool_calls", choice["finish_reason"])
	}
	usage := tail["usage"].(map[string]any)
	if usage["prompt_tokens"] != float64(74188) || usage["completion_tokens"] != float64(4310) || usage["total_tokens"] != float64(78498) {
		t.Errorf("usage = %v, want the completion's counts", usage)
	}
}

// TestSSEDeltaFramesCarryTheDeltaObjectVerbatim: the execution plane forwards
// the backend's delta OBJECT (content / reasoning_content / tool_calls); the
// frame embeds it as-is, and a bare string is still a content delta.
func TestSSEDeltaFramesCarryTheDeltaObjectVerbatim(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	if err := writeSSEDelta(&sb, "g", `{"reasoning_content":"th","tool_calls":[{"index":0,"id":"c0"}]}`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sb.String(), `"delta":{"reasoning_content":"th","tool_calls":[{"index":0,"id":"c0"}]}`) {
		t.Errorf("object delta frame = %s", sb.String())
	}
	sb.Reset()
	if err := writeSSEDelta(&sb, "g", "plain text"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sb.String(), `"delta":{"content":"plain text"}`) {
		t.Errorf("string delta frame = %s", sb.String())
	}
}
