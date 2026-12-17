package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// liveChunks is the gateway's live-display bus: the stream listener publishes
// job.chunk deltas (the retired queue_stream's live chunks) and a blocked
// streaming caller subscribes for its own job. Owned by this package: the
// listener is the only publisher, handleChat the only subscriber class.
var liveChunks = &chunkHub{subs: map[string]map[chan string]struct{}{}}

type chunkHub struct {
	mu   sync.Mutex
	subs map[string]map[chan string]struct{}
}

func (h *chunkHub) sub(jobID string) chan string {
	ch := make(chan string, 64)
	h.mu.Lock()
	if h.subs[jobID] == nil {
		h.subs[jobID] = map[chan string]struct{}{}
	}
	h.subs[jobID][ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *chunkHub) unsub(jobID string, ch chan string) {
	h.mu.Lock()
	if m := h.subs[jobID]; m != nil {
		delete(m, ch)
		if len(m) == 0 {
			delete(h.subs, jobID)
		}
	}
	h.mu.Unlock()
}

// pub delivers a delta to every subscriber (a slow subscriber's buffer drops
// deltas rather than blocking the run path — display smoothness only).
func (h *chunkHub) pub(jobID, delta string) {
	h.mu.Lock()
	targets := make([]chan string, 0, len(h.subs[jobID]))
	for ch := range h.subs[jobID] {
		targets = append(targets, ch)
	}
	h.mu.Unlock()
	for _, ch := range targets {
		select {
		case ch <- delta:
		default:
		}
	}
}

// writeSSEDelta frames one live delta as an OpenAI chat.completion.chunk.
// The write error is returned: a stream write failing means the caller is
// gone or its socket is wedged — the wait must treat it as client-gone, never
// keep a handler alive on a dead connection (the CLOSE-WAIT fd leak).
func writeSSEDelta(w io.Writer, jobID, delta string) error {
	// The execution plane forwards the backend's delta OBJECT verbatim
	// (content / reasoning_content / tool_calls fragments — the OpenAI chunk
	// shape the client already parses); a bare string is a content delta.
	obj := delta
	if !json.Valid([]byte(delta)) || len(delta) == 0 || delta[0] != '{' {
		d, _ := json.Marshal(delta)
		obj = `{"content":` + string(d) + `}`
	}
	_, err := io.WriteString(w, "data: {\"id\":"+jsonString(jobID)+
		",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":"+
		obj+",\"finish_reason\":null}]}\n\n")
	return err
}

// writeSSEKeepalive is the original's _chunk({}) frame (queue_stream.py:100-102)
// — a REAL chat.completion.chunk with an empty delta, emitted per poll while
// the caller waits its turn. An SSE comment never reaches an event parser;
// these frames keep every client's read alive (the 2026-10-31 drops). The
// write error is returned and is a client-gone signal (see writeSSEDelta).
func writeSSEKeepalive(w io.Writer, jobID string) error {
	_, err := io.WriteString(w, "data: "+jsonString(map[string]any{
		"id": "chatcmpl-" + jobID, "object": "chat.completion.chunk",
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": nil}},
	})+"\n\n")
	return err
}

// writeSSERole is the original's opening frame (queue_stream.py:68,
// self._chunk({"role": "assistant"})) — the stream commits with content the
// instant it opens. The write error is returned (see writeSSEDelta).
func writeSSERole(w io.Writer, jobID string) error {
	_, err := io.WriteString(w, "data: "+jsonString(map[string]any{
		"id": "chatcmpl-" + jobID, "object": "chat.completion.chunk",
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}},
	})+"\n\n")
	return err
}

// writeSSEFinish closes a live-delta stream (the content already flowed): the
// terminal chunk + [DONE], never the content twice. The terminal chunk is the
// same tail the replayed completion carries — the completion's finish_reason
// (stop | tool_calls) and its usage. Usage is what a client's context meter
// reads (OpenCode's footer): when live deltas came back (05e5681) the finish
// chunk was a bare "stop" and every live turn ended with no token counts —
// the meter went blank (operator, 2026-11-02). The write error is returned
// (see writeSSEDelta) — at terminal it is advisory, never a requeue.
func writeSSEFinish(w io.Writer, jobID string, comp chatCompletion, flusher http.Flusher) error {
	finish := "stop"
	if len(comp.Choices) > 0 && comp.Choices[0].FinishReason != "" {
		finish = comp.Choices[0].FinishReason
	}
	tail, err := json.Marshal(map[string]any{
		"id": jobID, "object": "chat.completion.chunk",
		"created": comp.Created, "model": comp.Model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		"usage":   comp.Usage,
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: "+string(tail)+"\n\ndata: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return err
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
