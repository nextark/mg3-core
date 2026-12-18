package gateway

import (
	"net/http"

	"github.com/nextark/mg3-core/core/control/arbiter"
	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// Receipts, status reads and queue overview (INV-gateway-3, INV-gateway-6, the
// wire/state shapes in docs/contracts/gateway.md).
//
// A NEW admit returns the async idempotent receipt (HTTP 202):
//
//	{"job_id": "...", "poll_url": "/v1/jobs/..."}
//
// A REPEAT admission of one stable identity returns the durable receipt in ANY
// state (INV-gateway-3), carrying the already_released marker (it rides
// queued/running/done AND the terminal states) and, for terminal states, the
// terminal marker — the typed terminal receipt every retry path stops on:
//
//	{"status": "done", "job_id": "...", "already_released": true, "terminal": true}
//
// The status is the durable outcome's TRUE state (the queue row is the one
// durable receipt, INV-queue-1): a cancelled or errored job answers
// `cancelled` / `error`, never a folded "done" (terminal-exactly-once).

// asyncReceipt is the HTTP 202 receipt for a new admit. Status and Priority
// are the reference receipt fields (enqueue_response_payload: `{"status","job_id","priority",...}`) the
// long-working clients hard-require (mg3_client.submit_chat validates the
// status vocabulary and the callers pin the echoed priority).
type asyncReceipt struct {
	JobID    string `json:"job_id"`
	PollURL  string `json:"poll_url"`
	Status   string `json:"status"`
	Priority int    `json:"priority"`
}

// repeatReceipt is the HTTP 200 durable receipt returned on repeat admission.
type repeatReceipt struct {
	Status          string `json:"status"`
	JobID           string `json:"job_id"`
	Priority        int    `json:"priority"`
	AlreadyReleased bool   `json:"already_released"`
	Terminal        bool   `json:"terminal"`
}

// writeReceipt writes the admit response: async 202 for a new admit, durable
// receipt (with markers) for a repeat. Both carry the durable status and the
// job's priority (the reference receipt fields).
func (s *Server) writeReceipt(w http.ResponseWriter, res admitResult) {
	if res.adopted {
		status := queueStatusString(res.status)
		writeJSON(w, http.StatusOK, repeatReceipt{
			Status:          status,
			JobID:           res.genID,
			Priority:        res.priority,
			AlreadyReleased: isTerminalOrHeld(res.status),
			Terminal:        isTerminal(res.status),
		})
		return
	}
	writeJSON(w, http.StatusAccepted, asyncReceipt{
		JobID:    res.genID,
		PollURL:  "/v1/jobs/" + res.genID,
		Status:   queueStatusString(res.status),
		Priority: res.priority,
	})
}

// writeAdmissionError writes a queue admission rejection as the stable
// admission_failed envelope with a sanitized upstream_code (INV-gateway-7),
// in the dual-emit error shape (errorEnvelope: the reference `{"error":{...}}`
// wrapper alongside the flat members). The body carries exactly the frozen
// member set (shared/spec/receipt.json StableError: code/upstream_code/
// message/error) — the reference's error objects carry no `retryable` member,
// so the wire never emits one; the queue's retryable classification stays an
// internal admission fact (AdmitResult.Retryable), surfaced to clients by
// upstream_code and the status class.
func writeAdmissionError(w http.ResponseWriter, adm queue.AdmitResult) {
	e := wire.AdmissionError{
		Code:         "admission_failed",
		UpstreamCode: wire.UpstreamSanitize(admissionErrorCode(adm.Error)),
		Message:      rejectMessage(adm.Error),
	}
	writeJSON(w, http.StatusConflict, errorEnvelope{AdmissionError: e, Error: e})
}

// admissionErrorCode maps a queue admission error to a sanitized upstream_code.
func admissionErrorCode(err error) string {
	if admErr, ok := err.(*queue.AdmissionError); ok {
		switch admErr.Field {
		case "persona": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "unknown_persona"
		case "session": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "session_required"
		case "priority": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "invalid_priority"
		case "job_id": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "invalid_job_id"
		case "subject": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "invalid_subject"
		case "persist", "get": // mg3-idiom: the queue package's AdmissionError.Field classification (Go-internal error taxonomy, not a wire enum) owner=gateway
			return "durable_persistence_failed"
		}
	}
	return "admission_failed"
}

// rejectMessage returns a stable message for a rejection.
func rejectMessage(err error) string {
	if err != nil {
		return err.Error()
	}
	return "admission failed"
}

// --- job status read (INV-gateway-6) ---------------------------------------

// jobStatus is the HTTP 200 job status read. Priority is the reference
// job_status_payload's top-level priority (: `"priority": int(st.get("priority") or 1)`) — the clients' retry-adopt path reads it off
// this body (persona_a's video_prompt_rewrite adopts `queued = prior` and
// compares `queued.get("priority")` against the requested priority; a missing
// member fails that comparison and kills the one-shot job). Error and Result
// are the reference status fields the long-working rewrite clients read off
// this surface; `not_found` keeps the reference's minimal read (no priority).
//
// ResumedAs is DISPLAY-ONLY recovery surfacing (additive, omitempty): when the
// polled generation was interrupted and its deterministic successor was
// minted, the body names the successor id so a polling wrapper can follow the
// live run instead of the cancelled corpse. It is not a contract change:
// INV-gateway-8 (the durable interruption + deterministic successor) and the
// ESC contract (cancel-on-disconnect, operator law 2026-10-30) are unchanged
// and must not be re-decided here. The member is present ONLY when a successor
// exists; every existing field keeps its exact shape and the `not_found` read
// stays minimal.
type jobStatus struct {
	Status    string         `json:"status"`
	JobID     string         `json:"job_id"`
	Priority  int            `json:"priority,omitempty"`
	Error     string         `json:"error,omitempty"`
	Result    map[string]any `json:"result,omitempty"`
	Queue     *queueInfo     `json:"queue,omitempty"`
	Execution *execInfo      `json:"execution,omitempty"`
	// ResumedAs is the interrupted generation's durable successor id
	// (display-only; omitted when none was minted — see resumedAsOf).
	ResumedAs string `json:"resumed_as,omitempty"`
}

// queueInfo is the queue-side status object. slot_id and hold_reason are null
// when the job is bound to no slot / held for no reason (receipt.json
// StatusQueue: string-or-null with a pattern and a closed enum). The empty
// string is neither (2026-11-03: every strict mirror refused the idle block).
type queueInfo struct {
	Position   int     `json:"position"`
	SlotID     *string `json:"slot_id"`
	HoldReason *string `json:"hold_reason"`
}

// nullWhenEmpty renders an absent string as JSON null, never "".
func nullWhenEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// execInfo is the execution-side status object.
type execInfo struct {
	Stage    string `json:"stage"`
	Purpose  string `json:"purpose"`
	Priority int    `json:"priority"`
}

// handleJobStatus reads a job by its contract-scoped id (INV-gateway-1/6).
// An unknown id is present-but-absent (HTTP 200 not_found), not an error.
// The generation record the id resolves through rides along so an interrupted
// generation can surface its successor (jobStatus.ResumedAs, display-only).
func (s *Server) handleJobStatus(w http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Path[len("/v1/jobs/"):]
	if jobID == "" || jobID == r.URL.Path {
		writeError(w, http.StatusBadRequest, "bad_request", "bad_request", "job id is required")
		return
	}
	qj, gen := s.resolveQueueJob(jobID)
	if qj == "" {
		// Scoped id not resolved to a queue job -> present-but-absent.
		writeJSON(w, http.StatusOK, jobStatus{Status: "not_found", JobID: jobID})
		return
	}
	job, err := s.queue.Get(qj)
	if err != nil {
		writeJSON(w, http.StatusOK, jobStatus{Status: "not_found", JobID: jobID})
		return
	}
	st := s.buildJobStatus(job)
	st.ResumedAs = resumedAsOf(gen)
	writeJSON(w, http.StatusOK, st)
}

// resolveQueueJob maps a contract-scoped id to the queue's durable job id via
// the generation store, returning the generation record it resolved through
// (nil for an unscoped id). An unscoped id (non-idempotent path) maps to the
// queue job id directly; a prepared-reply id (the caller-stable id the prepared
// surface admits) IS its own queue job id and resolves through the queue's
// durable row.
func (s *Server) resolveQueueJob(genID string) (string, *Generation) {
	if g, ok, _ := s.gen.get(genID); ok {
		return g.QueueJobID, &g
	}
	if _, err := s.queue.Get(genID); err == nil {
		return genID, nil
	}
	return "", nil
}

// resumedAsOf reports the durable successor id a status read surfaces as
// `resumed_as` (display-only recovery surfacing): the successor a caller's
// transport retry adopts (INV-gateway-8), so a polling wrapper follows the
// live run instead of the cancelled corpse. A generation with no minted
// successor reports "" (the member is omitted, never an empty string), and a
// REATTACHED generation is not a pointer to follow — the resume path stores
// its OWN id as its successor marker (stream.go handleResume), so a
// self-reference is never surfaced.
func resumedAsOf(gen *Generation) string {
	if gen == nil || gen.SuccessorID == "" || gen.SuccessorID == gen.GenID {
		return ""
	}
	return gen.SuccessorID
}

func (s *Server) buildJobStatus(job *queue.Job) jobStatus {
	status := queueStatusString(job.Status)
	// The receipt echoes the row's ADMITTED priority as-is (INV-queue-4): 0
	// included — a P0 root-lane row reports 0 (INV-queue-3 as amended
	// 2026-12-14), never a floored 1.
	prio := job.Priority
	// slot_id and hold_reason: null until the queue binds a slot or names a
	// hold (the slot is resolved at dispatch; the hold vocabulary is the
	// contract's closed enum) — never the empty string.
	ji := &queueInfo{Position: 0, SlotID: nullWhenEmpty(""), HoldReason: nullWhenEmpty("")}
	ei := &execInfo{
		Stage:    execStageFor(job.Status),
		Purpose:  job.JobClass,
		Priority: job.Priority,
	}
	return jobStatus{
		Status:    status,
		JobID:     job.JobID,
		Priority:  prio,
		Error:     job.Error,
		Result:    s.resultView(job),
		Queue:     ji,
		Execution: ei,
	}
}

// --- queue overview --------------------------------------------------------

// queueOverview is the HTTP 200 queue overview.
//
// Estimator additions (INV-queue-16 display use, D20 §3.6 use 1; additive,
// existing fields unchanged): per-job `starts_in` windows and per-card
// `frees_in` windows rendered from THE estimator (queue.NewEstimator — a
// second predictor exists nowhere), `avg_job_secs` store-backed from the
// queue's completed generations, and every waiting-job KV class flagged with
// `kv_class_source: "inferred"` (U1: it is inference, never fact). A window's
// `latest_secs` is null whenever the bound is unknown (missing data or beyond
// the horizon) — never a fabricated point.
type queueOverview struct {
	QueueDepth         int               `json:"queue_depth"`
	QueuedDepth        int               `json:"queued_depth"`
	RunningJobID       string            `json:"running_job_id"`
	RunningPriority    int               `json:"running_priority"`
	AvgJobSecs         int               `json:"avg_job_secs"`
	AvgJobSecsKnown    bool              `json:"avg_job_secs_known"`
	QueueLock          *string           `json:"queue_lock"`
	Jobs               []jobWindowView   `json:"jobs"`
	Cards              []cardWindowView  `json:"cards"`
	ExecutionScheduler execSchedulerView `json:"execution_scheduler"`
}

// execSchedulerView is the execution-scheduler snapshot in the overview.
type execSchedulerView struct {
	Continuation any `json:"continuation"`
	Stages       any `json:"stages"`
}

// jobWindowView is one queued job's advisory start window (display).
type jobWindowView struct {
	JobID         string     `json:"job_id"`
	StartsIn      windowView `json:"starts_in"`
	KVClass       string     `json:"kv_class"`
	KVClassSource string     `json:"kv_class_source"`
}

// cardWindowView is one chain entry's advisory free window (display).
type cardWindowView struct {
	Entry   string     `json:"entry"`
	FreesIn windowView `json:"frees_in"`
}

// windowView renders an INV-queue-16 window. LatestSecs is nil when the
// latest bound is unknown: unknown stays unknown on the wire.
type windowView struct {
	EarliestSecs float64  `json:"earliest_secs"`
	LatestSecs   *float64 `json:"latest_secs"`
}

func windowViewOf(w queue.Window) windowView {
	v := windowView{EarliestSecs: w.Earliest}
	if w.LatestKnown {
		latest := w.Latest
		v.LatestSecs = &latest
	}
	return v
}

// handleQueueOverview returns the queue overview (INV-gateway-1).
func (s *Server) handleQueueOverview(w http.ResponseWriter, r *http.Request) {
	// One estimator view reads each fact once: the rows (the store's one
	// snapshot), the rank, the overview's own counts and the observed
	// average (A2: the handler used to rank the
	// queue a second time and read the rows a third for the average). An
	// unreadable store is a named error, never an empty overview (nothing
	// queued and nothing readable are different facts; a deploy preflight
	// reads "idle" from this route).
	est := queue.NewEstimator(s.queue, s.displayFacts(), queue.DefaultEstimatorParams())
	wins := est.QueueWindows()
	if wins.RowsUnreadable {
		writeError(w, http.StatusServiceUnavailable, "status_unreported",
			"queue_unreadable",
			"the queue's rows are unreadable; the overview reports nothing rather than an idle queue")
		return
	}
	// The contract's execution_scheduler.continuation object is rendered as
	// null: the continuation engine behind it was deleted by the 2026-10-28
	// operator ruling, and the wire shape (the key present, null) is kept.
	cont := any(nil)
	// INV-queue-16 display: the one estimator renders the advisory windows,
	// fed the production facts (displayFacts below). A term the facts cannot
	// bound reads unknown and every latest bound that needs it stays null —
	// fail open preserved, never a fabricated remainder. The KV class it
	// reports for a waiting job is inference and is labeled so.
	jobViews := make([]jobWindowView, 0, len(wins.Jobs))
	for _, jw := range wins.Jobs {
		jobViews = append(jobViews, jobWindowView{
			JobID:         jw.JobID,
			StartsIn:      windowViewOf(jw.Start),
			KVClass:       jw.KVClass,
			KVClassSource: jw.KVClassSource,
		})
	}
	cardViews := make([]cardWindowView, 0, len(wins.Cards))
	for _, cw := range wins.Cards {
		cardViews = append(cardViews, cardWindowView{
			Entry:   cw.Entry,
			FreesIn: windowViewOf(cw.Free),
		})
	}
	// The overview's own facts come from the same snapshot the windows used
	// (the queued count, the longest-running row, the store-backed observed
	// average — a fact about completed generations, not a prediction; with
	// no completed generation the value is unknown and the flag says so).
	// queue_lock carries the standing card lock's word (CardLockSummary:
	// every standing lock's reason joined with "; "), null when none stands
	// (docs/contracts/queue.md "queue_lock"; display only, INV-config-5).
	lockSummary := s.arb.CardLockSummary()
	var lockWord *string
	if lockSummary != "" {
		lockWord = &lockSummary
	}
	ov := queueOverview{
		QueueDepth:         wins.QueuedCount,
		QueuedDepth:        wins.QueuedCount,
		RunningJobID:       wins.RunningJobID,
		RunningPriority:    wins.RunningPriority,
		AvgJobSecs:         wins.AvgJobSecs,
		AvgJobSecsKnown:    wins.AvgJobSecsKnown,
		QueueLock:          lockWord,
		Jobs:               jobViews,
		Cards:              cardViews,
		ExecutionScheduler: execSchedulerView{Continuation: cont, Stages: map[string]any{}},
	}
	writeJSON(w, http.StatusOK, ov)
}

// --- estimator facts (INV-queue-16 display wiring, D20 §3.2-§3.4) ----------

// displayFacts is the production queue.EstimatorFacts provider for the display
// path. It is built from the Server's own live references and reads them
// afresh on every estimator call:
//
//   - Claimable: the arbiter's read-only claimable-remainders accessor,
//     projected onto the estimator's remainder fields. ONE request reads the
//     arbiter ONCE (ClaimableAll, A5: the overview
//     used to call it once per card, so the host-RAM lock scan and the
//     residency probe ran per card instead of per view); every entry in the
//     request is then served from that one result. ClaimableAll is
//     side-effect-free: it never mutates state or takes a lease.
//   - Progress: the queue's live running rows and their stored generation
//     record (the queue's one measured generated_tokens source);
//   - ContinuationGrace: reported unknown (the continuation engine was
//     deleted by the 2026-10-28 operator ruling).
//
// Every seam fails open and nothing is fabricated: a term the sources cannot
// bound reports unknown (Known false) and the window's latest bound honestly
// renders null on the wire.
type displayFacts struct {
	arb *arbiter.Arbiter
	q   *queue.Queue
	// claimableM serves every entry of one request from the one ClaimableAll
	// result (A5: the residency probe is asked at most once per request).
	claimableM map[string]arbiter.ClaimableReport
}

// displayFacts builds the facts provider over the Server's live references.
// It returns a pointer so the estimator holds ONE instance for the whole
// request (A5: its ClaimableAll result is cached on that instance and every
// entry is served from the one arbiter read).
func (s *Server) displayFacts() *displayFacts {
	return &displayFacts{arb: s.arb, q: s.queue}
}

// Claimable projects the arbiter's claimable-free report onto the estimator's
// remainder fields (D20 §3.4). The arbiter is read once per request
// (ClaimableAll, A5): the residency probe's answer is one per view, not one
// per card, and a request with several entries pays for it once.
func (f *displayFacts) Claimable(entry string) queue.ClaimableFacts {
	if f.claimableM == nil {
		f.claimableM = f.arb.ClaimableAll()
	}
	st, ok := f.claimableM[entry]
	if !ok {
		return queue.ClaimableFacts{} // not a governed card (or unreported): fail open
	}
	if !st.Reported {
		return queue.ClaimableFacts{} // unreported card: fail open (Known false)
	}
	// The host-RAM mutex is released only by its holder (INV-arbiter-12): no
	// bounded remainder exists while it is held, so the claimable window
	// cannot be bounded — fail open rather than fabricate one. The same holds
	// for any blocker the arbiter reports as unbounded ("unreported").
	if st.HostRAM.Held ||
		st.Cooloff.State == arbiter.StateUnreported ||
		st.Maintenance.State == arbiter.StateUnreported ||
		st.FlipHysteresis.State == arbiter.StateUnreported ||
		st.DeferredRestore.State == arbiter.StateUnreported {
		return queue.ClaimableFacts{}
	}
	return queue.ClaimableFacts{
		CooloffRemainderSecs:        st.Cooloff.Secs,
		MaintenanceRemainderSecs:    st.Maintenance.Secs,
		FlipHysteresisRemainderSecs: st.FlipHysteresis.TimeToEligibleSecs,
		// The deferred restore rides the same flip-hold window (INV-arbiter-5:
		// the release-side restore proceeds when the hold unlocks), so the
		// window is counted ONCE, under flip hysteresis — the estimator sums
		// these fields and must never double-count one remainder. The restore
		// state itself is still reported by the arbiter accessor for state
		// displays.
		DeferredRestoreRemainderSecs: 0,
		// The mutex is free (a held mutex failed open above): no busy
		// remainder stands behind a startup.
		HostRAMBusySecs: 0,
		Known:           true,
	}
}

// Progress reports one running job's live generated-so-far from the queue's
// stored generation record (D20 §3.2). Only a live running job may be asked
// (the estimator's estDuration asks Progress for rows it already read as
// running — the caller knows the row), and TelemetryForJob is the only
// measured generated_tokens source. A job with no stored record reports
// nothing: the estimator falls back to the persona's completion history (a
// widening), never a fabricated count.
//
// It no longer fetches the job's full row (A3, K5/K7:
// the old q.Get read the row with its payload, error and result blobs only to
// test Status — one full-row read per running job per overview). The telemetry
// read stands: after 46a94327 it runs once per running job per view.
//
// K7, recorded in core/control/gateway/TODO.md: a running job that has no
// result yet has NO telemetry row (the row is written by CompleteResult), so
// this answers "unknown" for every running LLM job today — the estimator's
// "generated so far" has no live source.
func (f *displayFacts) Progress(jobID string) queue.ProgressFacts {
	rec, ok, err := f.q.TelemetryForJob(jobID)
	if err != nil || !ok || rec.Timings == nil {
		return queue.ProgressFacts{}
	}
	gen := rec.Timings.GeneratedTokens
	if gen <= 0 {
		// A zero/negative count is a measured zero or a field the backend did
		// not report (the telemetry record has no per-field unknown) — not a
		// live bound.
		return queue.ProgressFacts{}
	}
	return queue.ProgressFacts{GeneratedTokens: gen, Known: true}
}

// ContinuationGrace reports the live tool-gap/continuation grace. The
// continuation engine behind the fact was deleted by the 2026-10-28 operator
// ruling, so the production facts provider reports it unknown — unknown reads
// as no warm inference and no grace widening (the estimator never fabricates).
func (f *displayFacts) ContinuationGrace() queue.GraceFacts {
	return queue.GraceFacts{}
}

// --- status string + marker helpers ----------------------------------------

func queueStatusString(st queue.Status) string {
	switch st {
	case queue.StatusPrepared:
		return "prepared"
	case queue.StatusQueued:
		return "queued"
	case queue.StatusRunning:
		return "running"
	case queue.StatusDone:
		return "done"
	case queue.StatusError:
		return "error"
	case queue.StatusCancelled:
		return "cancelled"
	default:
		return string(st)
	}
}

func execStageFor(st queue.Status) string {
	if isTerminal(st) {
		return "terminal"
	}
	return "active"
}

func isTerminal(st queue.Status) bool {
	switch st {
	case queue.StatusDone, queue.StatusError, queue.StatusCancelled:
		return true
	default:
		return false
	}
}

// isTerminalOrHeld is the already_released marker: it rides queued/running/
// done AND the terminal states (done/error/cancelled — which add the terminal
// marker), the typed terminal receipt every retry path stops on (INV-gateway-3;
// the original's `{"status": <current>, "already_released": true, "terminal":
// true}` receipt, byte-faithful).
func isTerminalOrHeld(st queue.Status) bool {
	return st == queue.StatusQueued || st == queue.StatusRunning || st == queue.StatusDone ||
		isTerminal(st)
}
