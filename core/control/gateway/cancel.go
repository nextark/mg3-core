package gateway

import (
	"errors"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// cancelReasonCaller is the reason a caller's own cancel carries to the
// execution plane and into a prepared row's abandon mark.
const cancelReasonCaller = "caller_cancelled"

// errCancelUnwired is the refused delivery of a server built without the
// execution plane's cancel seam.
var errCancelUnwired = errors.New("cancel seam unwired")

// handleCancel withdraws a job its caller no longer wants:
// POST /v1/jobs/{jobID}/cancel (docs/contracts/gateway.md "Job cancel"). It
// runs the client-gone clear path under the caller's reason and answers the
// job status read: `cancelled` for a queued job, the abandon-marked `error`
// for a prepared one, `running` while a delivered abort travels to the
// backend, and an existing terminal unchanged. An abort that never reached the
// execution plane is a 503, never a quiet 200. A deliberate cancel is final:
// the generation turns terminal with its row and never resumes. Every answer
// is one `job_cancel job=… status_before=… outcome=…` line (the answered
// status, `cancel_not_delivered` or `not_found`).
func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "jobID")
	qj, gen := s.resolveQueueJob(jobID)
	if qj == "" {
		logCancel(jobID, "not_found", "not_found")
		writeJSON(w, http.StatusNotFound, jobStatus{Status: "not_found", JobID: jobID})
		return
	}
	before := "unreadable"
	if job, err := s.queue.Get(qj); err == nil {
		before = queueStatusString(job.Status)
	}
	delivery := s.requestJobCancel(qj, cancelReasonCaller)
	job, err := s.queue.Get(qj)
	if err != nil {
		logCancel(qj, before, "not_found")
		writeJSON(w, http.StatusNotFound, jobStatus{Status: "not_found", JobID: jobID})
		return
	}
	switch {
	case isTerminal(job.Status):
		if gen != nil && !gen.Terminal {
			if err := s.gen.markTerminal(gen.GenID, float64(s.clock.Now().Unix())); err != nil {
				log.Printf("gateway: cancelled job=%s left generation=%s non-terminal: %v", qj, gen.GenID, err)
			}
		}
	case delivery != nil:
		logCancel(qj, before, "cancel_not_delivered")
		writeError(w, http.StatusServiceUnavailable, "cancel_failed", "cancel_not_delivered",
			"the abort did not reach the execution plane and the job runs on: "+delivery.Error())
		return
	}
	status := s.buildJobStatus(job)
	logCancel(qj, before, status.Status)
	writeJSON(w, http.StatusOK, status)
}

// logCancel is the one decision line of an answered cancel.
func logCancel(job, before, outcome string) {
	log.Printf("job_cancel job=%s status_before=%s outcome=%s", job, before, outcome)
}
