package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/nextark/mg3-core/core/control/queue"
)

// Streaming re-attach surface (INV-gateway-8, D18).
//
// Two shapes:
//
//   - streamReplayIfReady is the simple case: a streaming request that finds a
//     generation already complete replays the completed answer as SSE chunks
//     ending in [DONE], as the request's one answer. A streaming request
//     that finds the generation not yet terminal writes nothing here: the
//     async receipt is its answer and the client polls /v1/jobs/{id}.
//
//   - handleGenerationReplay is the poll endpoint: a completed generation
//     replays its stored result as SSE; an in-flight generation returns its
//     current status so the client keeps polling.
//
//   - handleResume is the restart case: re-attach to the SAME generation. It
//     derives a deterministic successor id from the interrupted generation's
//     durable identity (NOT sha256(job_id+":resume")), requires released
//     execution ownership first (a dead process alone does not release it),
//     binds the successor to the SAME queue job (a retry mints no second job),
//     and preserves the already-published prefix (never appended to).
//
// The published prefix and the completed result both live in the durable
// generation store (store.go): the prefix survives a control-process restart,
// which is the invariant INV-gateway-8 enforces.

// SSE chunk framing (INV-gateway-8): each published chunk is a raw data line;
// the stream ends in the OpenAI terminator. Stored text joins chunks by '\n'.
const sseDone = "[DONE]"

// streamReplayIfReady replays a completed generation as SSE when a streaming
// request on the async route finds one already done, and reports whether it
// did. A generation that is not terminal, or has no result, writes nothing:
// the async receipt is the answer and the client polls /v1/jobs/{id}.
func (s *Server) streamReplayIfReady(w http.ResponseWriter, res admitResult) bool {
	if res.genID == "" {
		return false
	}
	g, ok, err := s.gen.get(res.genID)
	if err != nil {
		log.Printf("gateway: async replay: generation %s unreadable, answering the receipt: %v", res.genID, err)
		return false
	}
	if !ok || !g.Terminal || g.Result == "" {
		return false
	}
	writeSSE(w, g.Result)
	return true
}

// handleGenerationReplay replays a completed generation as SSE. An in-flight
// generation returns its status so the client keeps polling (not an error).
func (s *Server) handleGenerationReplay(w http.ResponseWriter, r *http.Request) {
	genID := r.URL.Path[len("/v1/generations/"):]
	if genID == "" || genID == r.URL.Path {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "generation id is required")
		return
	}
	g, ok, _ := s.gen.get(genID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found", "gen_id": genID})
		return
	}
	if g.Result != "" {
		// Terminal: replay the stored result as SSE chunks.
		writeSSE(w, g.Result)
		return
	}
	// In-flight: report current status so the client keeps polling.
	writeJSON(w, http.StatusOK, genStatusView(g))
}

// resumeRequest is the POST /v1/jobs/{jobID}/resume body. SuccessorID is
// optional: a client may present a successor id it derived itself; the gateway
// recomputes the canonical one and rejects a mismatch.
type resumeRequest struct {
	SuccessorID string `json:"successor_id,omitempty"`
}

// handleResume re-attaches an interrupted generation (INV-gateway-8). The
// client presents the contract-scoped id of the interrupted generation.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	const jobPrefix = "/v1/jobs/"
	const resumeSuffix = "/resume"
	if !strings.HasSuffix(r.URL.Path, resumeSuffix) || len(r.URL.Path) <= len(jobPrefix) {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "job id is required")
		return
	}
	jobID := r.URL.Path[len(jobPrefix) : len(r.URL.Path)-len(resumeSuffix)]
	g, ok, _ := s.gen.get(jobID)
	if !ok {
		// Present-but-absent: the client may admit a fresh identity.
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found", "job_id": jobID})
		return
	}
	var req resumeRequest
	if r.Body != nil {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			req.SuccessorID = stringField(body, "successor_id")
		}
	}

	// Recovery requires released execution ownership first. A dead process
	// alone does not release it (INV-gateway-8 rule 5): until the job's
	// quiescent/Result lands and the listener clears ownership, restart is
	// refused so the interrupted generation is never double-run.
	if !g.Released {
		// Rule 5 guards INTERRUPTED generations (work that ran). A generation
		// still in "admitted" never ran — no quiescent/Result will ever come
		// for it — so its ownership releases here (2026-10-29: a dead caller's
		// queued job otherwise blocked its own resume forever behind
		// "generation_not_released").
		if g.State == "admitted" {
			if rerr := s.gen.markReleased(g.GenID, float64(s.clock.Now().Unix())); rerr == nil {
				g.Released = true
			}
		}
		if !g.Released {
			writeError(w, http.StatusConflict, "admission_failed", "generation_not_released",
				"execution ownership not released; a dead process alone does not release it")
			return
		}
	}
	// A terminal generation is already complete; the result is replayable at
	// /v1/generations/{id}. Re-attach is for interrupted work only.
	if g.Terminal {
		writeError(w, http.StatusConflict, "admission_failed", "generation_terminal",
			"generation already terminal; replay the stored result instead")
		return
	}

	// Derive the deterministic successor id from the interrupted generation's
	// durable identity. It binds the same queue job, so the retry mints no
	// second job, and it is distinct from the interrupted id.
	successor := successorID(g)
	if req.SuccessorID != "" && req.SuccessorID != successor {
		writeError(w, http.StatusConflict, "admission_failed", "scoped_job_identity_conflict",
			"presented successor id does not match the deterministic derivation")
		return
	}

	// Record the successor generation bound to the SAME queue job, preserving
	// the already-published prefix (never appended to). Ownership is re-claimed
	// by the successor (Released cleared) so a fresh quiescent is required
	// before the next restart.
	now := float64(s.clock.Now().Unix())
	if err := s.gen.upsert(Generation{
		GenID:           successor,
		QueueJobID:      g.QueueJobID,
		Persona:         g.Persona,
		UID:             g.UID,
		State:           "reattached",
		Owner:           successor,
		Released:        false,
		PublishedPrefix: g.PublishedPrefix,
		SuccessorID:     successor,
		Result:          g.Result,
		Terminal:        false,
		CreatedTS:       now,
		UpdatedTS:       now,
	}, now); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "durable_persistence_failed",
			"resume: persist successor: "+err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, asyncReceipt{
		JobID:   successor,
		PollURL: "/v1/jobs/" + successor,
	})
}

// successorID derives the deterministic restart re-attach identity for an
// interrupted generation (INV-gateway-8). It is a pure function of the
// interrupted generation's durable identity (the idempotency uid and the
// queue job id it re-attaches to) plus a stable "resume" marker:
//
//	<jobIDScope>-resume-v1-<hex(sha256("resume\x00" + uid + "\x00" +
//	    queue_job_id))>
//
// The derivation binds the interrupted job's durable identity, never the
// client id, and is deliberately NOT sha256(job_id+":resume"): the
// multi-field NUL-separated base and the "resume-v1" marker keep the
// successor distinct from any first-admitted id (the first-admit namespace is
// `<jobIDScope>-<64hex>`). Two resumes of the same interrupted generation
// derive the same successor id (determinism, INV-config-9), and the successor
// binds the SAME queue job, so a retry mints no second job.
func successorID(g Generation) string {
	base := "resume\x00" + g.UID + "\x00" + g.QueueJobID
	sum := sha256.Sum256([]byte(base))
	return queue.JobIDScope + "-resume-v1-" + hex.EncodeToString(sum[:])
}

// writeSSE writes the SSE stream: the stream headers plus each stored chunk as
// a `data:` line, flushed per chunk, ending in the OpenAI [DONE] terminator.
// A writer that cannot flush (no http.Flusher) still writes the whole stream in
// one shot.
func writeSSE(w http.ResponseWriter, chunks string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	writeSSEChunks(w, chunks)
}

// writeSSEChunks writes ONLY the stream frames (the [DONE]-terminated data
// lines) for a stream whose headers are already committed — the wire-heartbeat
// stream (admission.go handleChat) commits its headers at admit time so the
// keepalives can flow while the queue works.
func writeSSEChunks(w http.ResponseWriter, chunks string) {
	flusher, _ := w.(http.Flusher)
	for _, chunk := range strings.Split(strings.TrimSpace(chunks), "\n") {
		if chunk == "" {
			continue
		}
		if _, err := io.WriteString(w, "data: "+chunk+"\n\n"); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if _, err := io.WriteString(w, "data: "+sseDone+"\n\n"); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func genStatusView(g Generation) map[string]any {
	return map[string]any{
		"status":   g.State,
		"gen_id":   g.GenID,
		"released": g.Released,
		"chunks":   len(strings.Split(strings.TrimSpace(g.PublishedPrefix), "\n")),
	}
}
