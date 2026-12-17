package lifecycle

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/execution/slot"
)

// A streamed turn the backend failed after its 200 (2026-11-14,
// excluded_runtime-deepseek): an excluded runtime's frames for an engine its silence watchdog ended
// mid-request — the role chunk, keep-alive comments, then the in-band error
// object and [DONE] (serve/server.py `_openai`, `except EngineDied`). The run
// is a failure carrying the backend's own reason, never an empty done turn.
const profileSEngineSilentStream = `data: {"id":"chatcmpl-77d7c56d01174241a52bd14f","object":"chat.completion.chunk","created":1794677613,"model":"mg3-excluded_runtime-deepseek","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

: keep-alive

: keep-alive

data: {"error": {"type": "server_error", "message": "the engine said nothing for 412 s during the request; the server ended the engine; the next request restarts it"}}

data: [DONE]

`

// A stream that simply ends: no error, no finish reason, no output.
const unfinishedStream = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: [DONE]

`

func streamBackend(t *testing.T, body string) *Backend {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return backendFor(t, completionManager(t, `{}`), srv)
}

func TestCompleteStreamInBandErrorIsTheRunsFailureWithTheBackendsReason(t *testing.T) {
	t.Parallel()
	b := streamBackend(t, profileSEngineSilentStream)
	res, err := b.CompleteStream(context.Background(), "job-silent", json.RawMessage(`{"messages":[]}`), "entry-A", func(string) {})
	if err == nil {
		t.Fatalf("an in-band backend error completed the run: %+v", res)
	}
	typed := slot.RunErrorOf(err)
	if typed.Class != slot.ClassTransient || typed.Code != slot.RunFailedCode {
		t.Errorf("class/code = %s/%s, want transient/run_failed (the same class as an excluded runtime's pre-stream 503)", typed.Class, typed.Code)
	}
	if !strings.Contains(typed.Msg, "the engine said nothing for 412 s") {
		t.Errorf("msg = %q, want the backend's own reason", typed.Msg)
	}
}

func TestCompleteStreamThatEndsWithoutAnAnswerIsNotAccepted(t *testing.T) {
	t.Parallel()
	b := streamBackend(t, unfinishedStream)
	res, err := b.CompleteStream(context.Background(), "job-cut", json.RawMessage(`{"messages":[]}`), "entry-A", func(string) {})
	if err != nil {
		t.Fatalf("CompleteStream: %v (a clean stream end is not a transport failure)", err)
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "no finish reason") {
		t.Fatalf("result err = %v, want the answer rule's no-finish-reason refusal", res.Err)
	}
}
