package lifecycle

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Live delivery (complete.go): with a delta sink attached the backend is asked
// to stream, every delta object is forwarded verbatim as it arrives, and the
// retained completion is synthesized from the same accumulation — content,
// reasoning_content, tool_calls merged by index, finish reason and usage.

const sseChunks = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"think"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.go\"}"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":17,"completion_tokens":9,"total_tokens":26},"timings":{"predicted_ms":42.0}}

data: [DONE]

`

func TestCompleteStreamForwardsDeltasAndSynthesizesToolCalls(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var request map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, &request)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseChunks)
	}))
	defer srv.Close()
	b := backendFor(t, completionManager(t, `{}`), srv)

	var deltas []map[string]any
	res, err := b.CompleteStream(context.Background(), "job-live", json.RawMessage(`{"messages":[],"stream":false}`), "entry-A",
		func(delta string) {
			var d map[string]any
			if err := json.Unmarshal([]byte(delta), &d); err != nil {
				t.Errorf("delta is not a JSON object: %q", delta)
				return
			}
			deltas = append(deltas, d)
		})
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}

	// The backend was asked to stream with usage on its final chunk.
	mu.Lock()
	if string(request["stream"]) != "true" || !strings.Contains(string(request["stream_options"]), "include_usage") {
		t.Errorf("backend request stream=%s stream_options=%s, want stream:true with include_usage", request["stream"], request["stream_options"])
	}
	mu.Unlock()

	// Every non-empty delta reached the sink verbatim: reasoning, 2x content,
	// 2x tool_calls fragments (the role-only and finish-only chunks carry none).
	if len(deltas) != 5 {
		t.Fatalf("forwarded deltas = %d (%v), want 5", len(deltas), deltas)
	}
	if deltas[0]["reasoning_content"] != "think" || deltas[1]["content"] != "Hel" || deltas[2]["content"] != "lo" {
		t.Errorf("delta order/content = %v, want reasoning then the two content pieces", deltas[:3])
	}
	if _, ok := deltas[3]["tool_calls"]; !ok {
		t.Errorf("tool_calls fragment not forwarded: %v", deltas[3])
	}

	// The retained completion carries everything the stream said.
	if res.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", res.FinishReason)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "read_file" || res.ToolCalls[0].Arguments["path"] != "a.go" {
		t.Fatalf("tool calls = %+v, want read_file with the merged arguments", res.ToolCalls)
	}
	var body map[string]any
	if err := json.Unmarshal(res.Payload, &body); err != nil {
		t.Fatalf("synthesized body: %v", err)
	}
	msg := body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "Hello" || msg["reasoning_content"] != "think" {
		t.Errorf("message = %v, want content Hello + reasoning think", msg)
	}
	if body["object"] != "chat.completion" || body["usage"].(map[string]any)["total_tokens"] != float64(26) {
		t.Errorf("object/usage = %v / %v, want chat.completion with the stream's usage", body["object"], body["usage"])
	}
}

func TestCompleteWithoutASinkPassesTheBodyThroughUnchanged(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, retryCompletion)
	}))
	defer srv.Close()
	b := backendFor(t, completionManager(t, `{}`), srv)
	if _, err := b.Complete(context.Background(), "job-plain", json.RawMessage(`{"messages":[],"stream":false}`), "entry-A"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen != `{"messages":[],"stream":false}` {
		t.Errorf("backend body = %s, want the admitted payload verbatim (no sink, no stream)", seen)
	}
}
