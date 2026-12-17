package gateway

// The render surface (docs/contracts/gateway.md "Render surface",
// docs/QUEUE_PLAN.md Appendix A; shared/spec/job-render-*.json): an executor
// registers its render jobs with the queue, its slots pull their assignments,
// report progress and the end. Every body is one strict JSON object (an
// unknown field, a wrong type or a trailing value is refused); errors use the
// gateway envelope with the codes of Appendix A.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nextark/mg3-core/core/control/queue"
)

// The render routes' own refusal codes beyond the queue's admission codes.
const (
	renderBodyInvalid      = "render_body_invalid"
	renderSlotInvalid      = "render_slot_invalid"
	renderWaitInvalid      = "render_wait_invalid"
	renderProgressInvalid  = "render_progress_invalid"
	renderFinishInvalid    = "render_finish_invalid"
	renderLeaseMismatch    = "render_lease_mismatch"
	renderJobFinished      = "render_job_finished"
	renderDefaultWaitSecs  = 25
	renderMaxWaitSecs      = 60
	renderMaxMessageChars  = 500
	renderMaxOutputs       = 100
	renderMaxOutputChars   = 256
	renderErrorCodePattern = `^[a-z_]{1,64}$`
)

var (
	renderSlotRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	renderCodeRe = regexp.MustCompile(renderErrorCodePattern)
)

// decodeRenderBody reads one strict JSON object into dst within the request
// body bound. A refusal is answered here (400 render_body_invalid, or the
// typed 413).
func decodeRenderBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w)
			return false
		}
		writeError(w, http.StatusBadRequest, "bad_request", renderBodyInvalid, "unreadable request body")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.More() || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		msg := "the body must be one JSON object with only the documented fields"
		if err != nil {
			msg += ": " + err.Error()
		}
		writeError(w, http.StatusBadRequest, "bad_request", renderBodyInvalid, msg)
		return false
	}
	return true
}

// numberOf passes a JSON number literal through as a json.Number; anything
// else present (a string, null, an object) reads as an invalid number, so the
// queue refuses it with that field's code in the plan's order.
func numberOf(raw json.RawMessage) json.Number {
	if len(raw) == 0 {
		return ""
	}
	var n json.Number
	if raw[0] == '"' || json.Unmarshal(raw, &n) != nil || n == "" {
		return "invalid"
	}
	return n
}

// renderJobBody is the POST /v1/render/jobs body (shared/spec/job-render-job.json).
type renderJobBody struct {
	Executor     string          `json:"executor"`
	ExternalRef  string          `json:"external_ref"`
	Priority     json.RawMessage `json:"priority"`
	Model        string          `json:"model"`
	Media        string          `json:"media"`
	Workflow     string          `json:"workflow"`
	Subject      string          `json:"subject"`
	Cards        []string        `json:"cards"`
	MinVRAMMB    json.RawMessage `json:"min_vram_mb"`
	HostRAMBytes json.RawMessage `json:"host_ram_bytes"`
	ExpectedSecs json.RawMessage `json:"expected_secs"`
}

// renderJobAnswer is the registration's answer.
type renderJobAnswer struct {
	JobID  string `json:"job_id"`
	Status string `json:"status"`
}

// writeRenderError answers a queue render refusal with its status and code.
func writeRenderError(w http.ResponseWriter, err error) {
	var re *queue.RenderError
	if !errors.As(err, &re) {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "queue_unreadable", "the queue's store is unreadable: "+err.Error())
		return
	}
	code := "bad_request"
	switch re.Status {
	case http.StatusConflict:
		code = "conflict"
	case http.StatusServiceUnavailable:
		code = "unavailable"
	}
	writeError(w, re.Status, code, re.Code, re.Message)
}

// handleRenderJobs serves POST /v1/render/jobs (QUEUE_PLAN C.3).
func (s *Server) handleRenderJobs(w http.ResponseWriter, r *http.Request) {
	var b renderJobBody
	if !decodeRenderBody(w, r, &b) {
		return
	}
	j, created, err := s.queue.AdmitRender(queue.RenderInput{
		Executor: b.Executor, ExternalRef: b.ExternalRef, Priority: numberOf(b.Priority),
		Model: b.Model, Media: b.Media, Workflow: b.Workflow, Subject: b.Subject, Cards: b.Cards,
		MinVRAMMB: numberOf(b.MinVRAMMB), HostRAMBytes: numberOf(b.HostRAMBytes), ExpectedSecs: numberOf(b.ExpectedSecs),
	})
	if err != nil {
		writeRenderError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, renderJobAnswer{JobID: j.JobID, Status: queueStatusString(j.Status)})
}

// renderNextBody is the POST /v1/render/next body (shared/spec/job-render-next.json).
type renderNextBody struct {
	Executor string          `json:"executor"`
	Slot     string          `json:"slot"`
	Cards    []string        `json:"cards"`
	WaitSecs json.RawMessage `json:"wait_secs"`
}

// handleRenderNext serves the slot's long poll (QUEUE_PLAN C.4): 200 with an
// assignment, 204 when nothing came within wait_secs.
func (s *Server) handleRenderNext(w http.ResponseWriter, r *http.Request) {
	var b renderNextBody
	if !decodeRenderBody(w, r, &b) {
		return
	}
	exec, ok := s.reg.RenderExecutor(b.Executor)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", queue.RenderExecutorUnknown, "no render executor "+b.Executor+" is registered")
		return
	}
	if !renderSlotRe.MatchString(b.Slot) {
		writeError(w, http.StatusBadRequest, "bad_request", renderSlotInvalid, "slot must match ^[A-Za-z0-9._-]{1,64}$")
		return
	}
	if !distinctSubset(b.Cards, exec.Cards()) {
		writeError(w, http.StatusBadRequest, "bad_request", queue.RenderCardsInvalid, "cards must be distinct cards of the executor, at least one")
		return
	}
	wait := renderDefaultWaitSecs
	if n := numberOf(b.WaitSecs); n != "" {
		v, err := n.Int64()
		if err != nil || v < 1 || v > renderMaxWaitSecs {
			writeError(w, http.StatusBadRequest, "bad_request", renderWaitInvalid, "wait_secs is an integer 1..60")
			return
		}
		wait = int(v)
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(wait)*time.Second)
	defer cancel()
	slot, refusal := s.render.register(ctx, b.Executor, b.Slot, b.Cards)
	if slot == nil {
		writeError(w, http.StatusConflict, "conflict", refusal, "the slot runs a render job; finish it first")
		return
	}
	s.queue.Wake()
	var a *renderAssignment
	select {
	case a = <-slot.ch:
	case <-slot.replaced:
		writeError(w, http.StatusConflict, "conflict", renderSlotReplaced, "a newer poll of this slot replaced this one")
		return
	case <-ctx.Done():
		if !s.render.leave(slot) {
			a = <-slot.ch // an offer in flight resolves the slot
		}
	}
	if a == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// distinctSubset reports whether cards is a non-empty duplicate-free subset of
// allowed.
func distinctSubset(cards, allowed []string) bool {
	if len(cards) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, c := range cards {
		if seen[c] || !slices.Contains(allowed, c) {
			return false
		}
		seen[c] = true
	}
	return true
}

// renderJobFor resolves the job a progress or finish names: 404 for an
// unknown or non-render job, 410 for a finished one, 409 for a lease id that
// is not the running job's. It answers the run and the row, or false when the
// refusal is written.
func (s *Server) renderJobFor(w http.ResponseWriter, r *http.Request, leaseID string) (*renderRun, *queue.Job, bool) {
	jobID := chi.URLParam(r, "jobID")
	j, err := s.queue.Get(jobID)
	if err != nil || !j.IsRender() {
		writeError(w, http.StatusNotFound, "not_found", "not_found", "no render job "+jobID)
		return nil, nil, false
	}
	if j.Status != queue.StatusRunning {
		if j.Status == queue.StatusDone || j.Status == queue.StatusError || j.Status == queue.StatusCancelled {
			// A job that ended outside the lane (a cancel, a lost race) frees
			// its lease and slot now, not at the 180 s sweep (review 2026-11-25).
			if run := s.render.runFor(jobID); run != nil {
				s.render.finished(run)
			}
			writeError(w, http.StatusGone, "gone", renderJobFinished, "the render job is "+string(j.Status))
			return nil, nil, false
		}
	}
	if !s.render.leaseMatches(jobID, leaseID) {
		writeError(w, http.StatusConflict, "conflict", renderLeaseMismatch, "lease_id is not the running job's lease")
		return nil, nil, false
	}
	run := s.render.runFor(jobID)
	if run == nil {
		writeError(w, http.StatusConflict, "conflict", renderLeaseMismatch, "the render job runs on no lease of this lane")
		return nil, nil, false
	}
	return run, j, true
}

// renderProgressBody is the progress body (shared/spec/job-render-progress.json).
type renderProgressBody struct {
	LeaseID string   `json:"lease_id"`
	Phase   string   `json:"phase"`
	Step    *int64   `json:"step"`
	Steps   *int64   `json:"steps"`
	Rate    *float64 `json:"rate"`
	Unit    string   `json:"unit"`
}

// renderState is the progress and finish answer.
type renderState struct {
	State string `json:"state"`
}

// handleRenderProgress serves POST /v1/render/jobs/{jobID}/progress
// (QUEUE_PLAN C.5): it stores the progress, renews the lease and answers
// running, or cancel after a cancel request.
func (s *Server) handleRenderProgress(w http.ResponseWriter, r *http.Request) {
	var b renderProgressBody
	if !decodeRenderBody(w, r, &b) {
		return
	}
	if !slices.Contains(queue.RenderPhases, b.Phase) || b.Step == nil || b.Steps == nil ||
		*b.Step < 0 || *b.Step > *b.Steps || b.Rate == nil || !finiteNonNegative(*b.Rate) ||
		!slices.Contains(queue.RenderRateUnits, b.Unit) {
		writeError(w, http.StatusBadRequest, "bad_request", renderProgressInvalid,
			"progress needs phase loading|sampling|decoding|saving, 0 <= step <= steps, a finite rate >= 0 and unit it/s|s/it")
		return
	}
	run, j, ok := s.renderJobFor(w, r, b.LeaseID)
	if !ok {
		return
	}
	if err := s.queue.SetRenderProgress(j.JobID, queue.RenderProgress{Phase: b.Phase, Step: *b.Step, Steps: *b.Steps,
		Rate: *b.Rate, Unit: b.Unit, UpdatedTS: float64(s.clock.Now().UnixNano()) / 1e9}); err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "queue_unreadable", "the progress could not be stored: "+err.Error())
		return
	}
	state := "running"
	if s.render.beat(run, j.Priority) {
		state = "cancel"
	}
	writeJSON(w, http.StatusOK, renderState{State: state})
}

func finiteNonNegative(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 }

// renderFinishBody is the finish body (shared/spec/job-render-finish.json).
type renderFinishBody struct {
	LeaseID string   `json:"lease_id"`
	Status  string   `json:"status"`
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Outputs []string `json:"outputs"`
	Steps   *int64   `json:"steps"`
	Rate    *float64 `json:"rate"`
	Unit    string   `json:"unit"`
	LoadMs  *int64   `json:"load_ms"`
}

// valid checks the finish body's values (QUEUE_PLAN C.5).
func (b renderFinishBody) valid() bool {
	switch b.Status {
	case queue.RenderFinishDone, queue.RenderFinishCancelled:
		if b.Code != "" {
			return false
		}
	case queue.RenderFinishError:
		if !renderCodeRe.MatchString(b.Code) {
			return false
		}
	default:
		return false
	}
	if len([]rune(b.Message)) > renderMaxMessageChars || len(b.Outputs) > renderMaxOutputs {
		return false
	}
	for _, o := range b.Outputs {
		if len([]rune(o)) > renderMaxOutputChars {
			return false
		}
	}
	if (b.Steps != nil && *b.Steps < 0) || (b.Rate != nil && !finiteNonNegative(*b.Rate)) ||
		(b.LoadMs != nil && *b.LoadMs < 0) {
		return false
	}
	return b.Unit == "" || slices.Contains(queue.RenderRateUnits, b.Unit)
}

// handleRenderFinish serves POST /v1/render/jobs/{jobID}/finish (QUEUE_PLAN
// C.5): the terminal, the telemetry row and the card's handover.
func (s *Server) handleRenderFinish(w http.ResponseWriter, r *http.Request) {
	var b renderFinishBody
	if !decodeRenderBody(w, r, &b) {
		return
	}
	if !b.valid() {
		writeError(w, http.StatusBadRequest, "bad_request", renderFinishInvalid,
			"finish needs status done|error|cancelled, code ^[a-z_]{1,64}$ on error only, a message of at most 500 characters, at most 100 outputs of at most 256, non-negative figures and unit it/s|s/it")
		return
	}
	run, j, ok := s.renderJobFor(w, r, b.LeaseID)
	if !ok {
		return
	}
	f := queue.RenderFinish{Status: b.Status, Code: b.Code, Message: b.Message, Outputs: b.Outputs,
		Unit: b.Unit, Entry: run.entry, StartedAt: j.StartedAt}
	if b.Steps != nil {
		f.Steps = *b.Steps
	}
	if b.Rate != nil {
		f.Rate = *b.Rate
	}
	if b.LoadMs != nil {
		f.LoadMs = *b.LoadMs
	}
	if _, err := s.queue.FinishRender(j.JobID, f); err != nil {
		if errors.Is(err, queue.ErrStateMismatch) {
			s.render.finished(run) // ended elsewhere: free the lease and slot now
			writeError(w, http.StatusGone, "gone", renderJobFinished, "the render job already ended")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "queue_unreadable", "the finish could not be written: "+err.Error())
		return
	}
	s.render.finished(run)
	writeJSON(w, http.StatusOK, renderState{State: b.Status})
}
