package queue

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/nextark/mg3-core/core/wire"
)

// Render jobs in the queue (docs/QUEUE_PLAN.md R8, §5 Packet C; INV-queue-26).
//
// A render job (an executor's render-backend work, Persona-A's today) is a queue row
// like an LLM job: it is admitted here (POST /v1/render/jobs), ranked with the
// LLM work by the one ordering (preferredOver), and offered through its own
// channel (RenderAdmit, the gateway's RenderLane) to one of the cards it
// declared it fits, in its declared order. Its executor's slot runs it and
// reports progress and the end; mg3 never runs it. Per function, a render row
// differs in one branch each: its chain is its declared cards (chainFor), its
// runtime on every entry is "render:<model>" (runtimeOn), its capability is
// "render.<media>"; it has no session (no canary, no residency of its own), a
// neutral KV rank and no named model; the source breaker skips it and the
// entry breaker counts it.

// RenderRuntimePrefix prefixes a render model to name its runtime on an entry
// (QUEUE_PLAN C.3): "render:model-render".
const RenderRuntimePrefix = "render:"

// RenderJobIDPrefix is the render job identity's prefix (QUEUE_PLAN C.3).
const RenderJobIDPrefix = "render-v1-"

// The render admission refusals (QUEUE_PLAN C.3, Appendix A): the
// upstream_code of each answer, checked in this order.
const (
	RenderExecutorUnknown  = "render_executor_unknown"
	RenderRefInvalid       = "render_ref_invalid"
	RenderPriorityInvalid  = "render_priority_invalid"
	RenderModelInvalid     = "render_model_invalid"
	RenderMediaInvalid     = "render_media_invalid"
	RenderCardsInvalid     = "render_cards_invalid"
	RenderResourcesInvalid = "render_resources_invalid"
	RenderLabelInvalid     = "render_label_invalid"
	RenderRefConflict      = "render_ref_conflict"
	RenderRefFinished      = "render_ref_finished"
	RenderCapacity         = "render_capacity"
)

// The render field grammars (QUEUE_PLAN C.3).
var (
	renderRefRe   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	renderModelRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	renderLabelRe = regexp.MustCompile(`^[ -~]{0,64}$`)
)

// The render media (QUEUE_PLAN C.3).
const (
	RenderMediaImage = "image"
	RenderMediaVideo = "video"
)

// RenderInput is one render registration (the POST /v1/render/jobs body).
// The numbers arrive as JSON numbers so their checks run here, in the
// refusal order; an absent priority is "" (required), an absent resource
// figure is "" (zero).
type RenderInput struct {
	Executor     string
	ExternalRef  string
	Priority     json.Number
	Model        string
	Media        string
	Workflow     string
	Subject      string
	Cards        []string
	MinVRAMMB    json.Number
	HostRAMBytes json.Number
	ExpectedSecs json.Number
}

// RenderError is one refused render call: the HTTP status and the
// upstream_code the gateway answers with (Appendix A).
type RenderError struct {
	Status  int
	Code    string
	Message string
}

func (e *RenderError) Error() string { return e.Code + ": " + e.Message }

func renderRefusal(status int, code, msg string) *RenderError {
	return &RenderError{Status: status, Code: code, Message: msg}
}

// RenderJobID is the render job identity (QUEUE_PLAN C.3):
// "render-v1-" + hex(sha256(executor + "\x00" + external_ref)).
func RenderJobID(executor, ref string) string {
	sum := sha256.Sum256([]byte(executor + "\x00" + ref))
	return RenderJobIDPrefix + hex.EncodeToString(sum[:])
}

// wholeNumber parses a JSON number that must be an integer in [lo, hi].
func wholeNumber(n json.Number, lo, hi float64) (int64, bool) {
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f != math.Trunc(f) || f < lo || f > hi {
		return 0, false
	}
	return int64(f), true
}

// AdmitRender admits one render registration (QUEUE_PLAN C.3). It answers
// the row and whether it was created now. A refusal is a *RenderError
// carrying its status and code; a store failure is a plain error. Every check
// runs in the plan's order, then the identity: a non-terminal row of the same
// ref is answered as it stands (a queued row takes a changed priority and
// keeps its queued_ts; every other field must match), a terminal one is
// render_ref_finished. A re-registration is never capacity-refused.
func (q *Queue) AdmitRender(in RenderInput) (Job, bool, error) {
	defer q.syncDemand()
	exec, ok := q.reg.RenderExecutor(in.Executor)
	if !ok {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderExecutorUnknown, "no render executor "+strconv.Quote(in.Executor)+" is registered")
	}
	if !renderRefRe.MatchString(in.ExternalRef) {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderRefInvalid, "external_ref must match ^[A-Za-z0-9._:-]{1,128}$")
	}
	prio, ok := wholeNumber(in.Priority, 1, 5)
	if in.Priority == "" || !ok {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderPriorityInvalid, "priority is required, an integer 1..5")
	}
	if !renderModelRe.MatchString(in.Model) {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderModelInvalid, "model must match ^[A-Za-z0-9._-]{1,64}$")
	}
	if in.Media != RenderMediaImage && in.Media != RenderMediaVideo {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderMediaInvalid, "media must be image or video")
	}
	if err := renderCardsValid(exec.Cards(), in.Cards); err != nil {
		return Job{}, false, err
	}
	var res [3]int64
	for i, n := range []json.Number{in.MinVRAMMB, in.HostRAMBytes, in.ExpectedSecs} {
		if n == "" {
			continue
		}
		v, ok := wholeNumber(n, 0, math.MaxInt64)
		if !ok {
			return Job{}, false, renderRefusal(http.StatusBadRequest, RenderResourcesInvalid, "min_vram_mb, host_ram_bytes and expected_secs are integers >= 0")
		}
		res[i] = v
	}
	if !renderLabelRe.MatchString(in.Workflow) || !renderLabelRe.MatchString(in.Subject) {
		return Job{}, false, renderRefusal(http.StatusBadRequest, RenderLabelInvalid, "workflow and subject are printable ASCII, at most 64 characters")
	}
	want := Job{
		JobID:        RenderJobID(in.Executor, in.ExternalRef),
		Kind:         KindRender,
		Executor:     in.Executor,
		ExternalRef:  in.ExternalRef,
		RenderModel:  in.Model,
		Media:        in.Media,
		Workflow:     in.Workflow,
		Subject:      in.Subject,
		Persona:      in.Executor,
		Capability:   "render." + in.Media,
		Priority:     int(prio),
		Chain:        append([]string(nil), in.Cards...),
		MinVRAMMB:    int(res[0]),
		HostRAMBytes: res[1],
		Status:       StatusQueued,
	}
	if existing, ok, err := q.store.findByID(want.JobID); err != nil {
		return Job{}, false, err
	} else if ok {
		j, err := q.reRegisterRender(existing, want)
		return j, false, err
	}
	n, err := q.store.countRenderLive(in.Executor)
	if err != nil {
		return Job{}, false, err
	}
	if n >= exec.Capacity() {
		return Job{}, false, renderRefusal(http.StatusServiceUnavailable, RenderCapacity, "the executor's render rows reach its capacity; retry later")
	}
	now := float64(q.clock.Now().Unix())
	want.QueuedAt, want.UpdatedAt = now, now
	if err := q.store.insert(want, now); err != nil {
		// A concurrent registration of the same ref won the unique index:
		// answer as a re-registration of its row.
		if existing, ok, ferr := q.store.findByID(want.JobID); ferr == nil && ok {
			j, rerr := q.reRegisterRender(existing, want)
			return j, false, rerr
		}
		return Job{}, false, err
	}
	q.notifyWakes()
	return want, true, nil
}

// renderCardsValid checks the declared cards: 1..N of the executor's cards,
// no duplicates.
func renderCardsValid(allowed, cards []string) error {
	if len(cards) == 0 || len(cards) > len(allowed) {
		return renderRefusal(http.StatusBadRequest, RenderCardsInvalid, "cards must list 1.."+strconv.Itoa(len(allowed))+" of the executor's cards")
	}
	seen := map[string]bool{}
	for _, c := range cards {
		if seen[c] || !slices.Contains(allowed, c) {
			return renderRefusal(http.StatusBadRequest, RenderCardsInvalid, "cards must be distinct cards of the executor: "+strconv.Quote(c))
		}
		seen[c] = true
	}
	return nil
}

// reRegisterRender answers a registration of a ref that has a row: terminal
// -> render_ref_finished; a changed field other than the priority ->
// render_ref_conflict; a queued row takes a changed priority (keeping its
// queued_ts); any other non-terminal row answers as it stands.
func (q *Queue) reRegisterRender(have, want Job) (Job, error) {
	if have.Status.terminal() {
		return have, renderRefusal(http.StatusConflict, RenderRefFinished, "the ref's job is "+string(have.Status)+"; a re-run uses a new ref")
	}
	if !have.IsRender() || have.Executor != want.Executor || have.ExternalRef != want.ExternalRef ||
		have.RenderModel != want.RenderModel || have.Media != want.Media || have.Workflow != want.Workflow ||
		have.Subject != want.Subject || !slices.Equal(have.Chain, want.Chain) ||
		have.MinVRAMMB != want.MinVRAMMB || have.HostRAMBytes != want.HostRAMBytes {
		return have, renderRefusal(http.StatusConflict, RenderRefConflict, "the ref is registered with other facts; only a queued job's priority may change")
	}
	if have.Status != StatusQueued || have.Priority == want.Priority {
		return have, nil
	}
	now := float64(q.clock.Now().Unix())
	j, changed, err := q.store.cas(have.JobID,
		`UPDATE jobs SET priority=?, updated_at=? WHERE job_id=? AND status='queued'`,
		want.Priority, now, have.JobID)
	if err == nil && !changed {
		// It left the queue in between: answer the row as it stands now.
		cur, ok, ferr := q.store.findByID(have.JobID)
		if ferr != nil || !ok {
			return have, ferr
		}
		return cur, nil
	}
	if err != nil {
		return have, err
	}
	q.notifyWakes()
	return j, nil
}

// countRenderLive counts the executor's render rows that are not terminal
// (its capacity's measure, QUEUE_PLAN C.1).
func (s *store) countRenderLive(executor string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind = 'render' AND executor = ?
		AND status IN ('queued','running','prepared')`, executor).Scan(&n)
	return n, err
}

// RenderProgress is one render job's latest progress report (QUEUE_PLAN C.5,
// the job_progress row).
type RenderProgress struct {
	Phase     string
	Step      int64
	Steps     int64
	Rate      float64
	Unit      string
	UpdatedTS float64
}

// The render progress phases and rate units (QUEUE_PLAN C.5).
var (
	RenderPhases    = []string{"loading", "sampling", "decoding", "saving"}
	RenderRateUnits = []string{"it/s", "s/it"}
)

// SetRenderProgress upserts a running render job's progress row. It bumps NO
// store revision (A4, K6): a progress row is held by no cache that follows
// the revision — the rows and queued-rows caches hold job rows, and the
// telemetry cache holds the telemetry ledger, none holds a job_progress row
// (grep: the only reader is RenderProgressFor, a direct read). Bumping
// threw away both cards' telemetry ledgers and re-scanned the rows after
// every progress report for a fact no cache holds.
func (q *Queue) SetRenderProgress(jobID string, p RenderProgress) error {
	return busyRetry(func() error {
		_, err := q.store.db.Exec(`INSERT INTO job_progress (job_id, phase, step, steps, rate, unit, updated_ts)
			VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(job_id) DO UPDATE SET phase=excluded.phase, step=excluded.step, steps=excluded.steps,
				rate=excluded.rate, unit=excluded.unit, updated_ts=excluded.updated_ts`,
			jobID, p.Phase, p.Step, p.Steps, p.Rate, p.Unit, p.UpdatedTS)
		return err
	})
}

// RenderProgressFor answers the stored progress of a job (ok false when it
// has reported none).
func (q *Queue) RenderProgressFor(jobID string) (RenderProgress, bool, error) {
	var p RenderProgress
	err := q.store.db.QueryRow(`SELECT phase, step, steps, rate, unit, updated_ts FROM job_progress WHERE job_id=?`, jobID).
		Scan(&p.Phase, &p.Step, &p.Steps, &p.Rate, &p.Unit, &p.UpdatedTS)
	if errors.Is(err, sql.ErrNoRows) {
		return RenderProgress{}, false, nil
	}
	return p, err == nil, err
}

// RenderFinish is one render job's end as its executor reports it
// (QUEUE_PLAN C.5). Entry is the card it ran on, StartedAt its start (unix
// seconds); the rest is the finish body.
type RenderFinish struct {
	Status    string
	Code      string
	Message   string
	Outputs   []string
	Steps     int64
	Rate      float64
	Unit      string
	LoadMs    int64
	Entry     string
	StartedAt float64
}

// The render finish statuses and codes (QUEUE_PLAN C.5).
const (
	RenderFinishDone      = "done"
	RenderFinishError     = "error"
	RenderFinishCancelled = "cancelled"
	// RenderBackendFailed is the executor's code for a card or a render backend that
	// died: it counts on the entry breaker as wire.CodeRunFailed.
	RenderBackendFailed = "backend_failed"
	// RenderErrorCode is the terminal code of any other render error.
	RenderErrorCode = "render_error"
	// RenderStalledCode is the terminal code of a render job whose executor
	// stopped reporting (the lane's stall sweeper).
	RenderStalledCode = "render_stalled"
)

// renderResult is a done render job's retained result.
type renderResult struct {
	Outputs []string `json:"outputs"`
	Steps   int64    `json:"steps"`
	Rate    float64  `json:"rate"`
	Unit    string   `json:"unit"`
}

// FinishRender writes a running render job's terminal from its executor's
// report and records its one telemetry row (kind render, model = its runtime,
// card = the entry, switch_ms = the load time). done -> the done path with
// the outputs; error with backend_failed -> Fail(wire.CodeRunFailed), so the
// entry breaker counts the card; any other error -> Fail(render_error, code:
// message); cancelled -> Cancel. A job that already ended answers
// ErrStateMismatch with its row.
func (q *Queue) FinishRender(jobID string, f RenderFinish) (*Job, error) {
	j, err := q.Get(jobID)
	if err != nil {
		return nil, err
	}
	if !j.IsRender() {
		return nil, ErrNotFound
	}
	if j.Status.terminal() {
		return j, ErrStateMismatch
	}
	runtime := RenderRuntimePrefix + j.RenderModel
	var out *Job
	switch f.Status {
	case RenderFinishDone:
		outputs := f.Outputs
		if outputs == nil {
			outputs = []string{}
		}
		out, err = q.completeWith(jobID, renderResult{Outputs: outputs, Steps: f.Steps, Rate: f.Rate, Unit: f.Unit}, false, runtime, f.Entry)
	case RenderFinishError:
		if f.Code == RenderBackendFailed {
			out, err = q.Fail(jobID, wire.CodeRunFailed, f.Message)
		} else {
			out, err = q.Fail(jobID, RenderErrorCode, f.Code+": "+f.Message)
		}
	case RenderFinishCancelled:
		out, err = q.Cancel(jobID)
		if err == nil {
			q.notifyTerminal(jobID)
		}
	default:
		return nil, errors.New("render finish: unknown status " + strconv.Quote(f.Status))
	}
	if err != nil {
		return out, err
	}
	// The job has ended: that is the finish's answer. Its telemetry row is
	// evidence for the estimator; a failed write is named in the journal and
	// loses one sample, it does not turn a finished job into a failed finish
	// (the caller kept the card and its lease for a job that was over).
	now := float64(q.clock.Now().Unix())
	if terr := q.store.recordRenderTelemetry(jobID, runtime, f.Entry, f.StartedAt, now, f); terr != nil {
		log.Printf("render_telemetry_unwritten job=%s runtime=%s entry=%s err=%v", jobID, runtime, f.Entry, terr)
	}
	return out, nil
}

// recordRenderTelemetry writes a render job's one telemetry row (QUEUE_PLAN
// C.5): no token figures, the render runtime, the card, the load time as
// switch_ms, started and finished, and the sampling figures.
func (s *store) recordRenderTelemetry(jobID, runtime, card string, started, finished float64, f RenderFinish) error {
	model, cardArg := nullStringArg(runtime), nullStringArg(card)
	args := []any{jobID, nil, nil, nil, nil, nil, nil, nil, nil, float64(f.LoadMs),
		KindRender, model, cardArg, realOrZero(started), realOrZero(finished),
		KindRender, f.Steps, f.Rate, f.Unit}
	return s.insertTelemetry(args, model, cardArg)
}

// RunningRender answers the running render rows (the lane's rebuild at
// control start, QUEUE_PLAN C.5).
func (q *Queue) RunningRender() ([]Job, error) {
	rows, err := q.store.listLight(`SELECT ` + scanColumns + ` FROM jobs WHERE status = 'running' AND kind = 'render' ORDER BY started_ts ASC, rowid ASC`)
	return rows, err
}

// NextFor answers the job the ordering would dispatch to entry now
// (QUEUE_PLAN C.5's handover): the most urgent queued job by preferredOver
// whose chain contains entry, with the holds a dispatch pass applies to it
// (the correctness holds, the deploy drain and the refusal cooldown), and the
// entry's busy state ignored. The finishing run supplies the actual resident
// model for the runtime tiebreak on this entry. A pure read: it writes no anchor, no hold
// record and no evidence. nil when no queued job could take the entry.
func (q *Queue) NextFor(entry, resident string) (*Job, error) {
	rows, err := q.store.listQueued()
	if err != nil {
		return nil, err
	}
	o := q.order
	now := float64(q.clock.Now().Unix())
	runtimeRank := func(j Job) int {
		if resident == "" || o.runtimeOn == nil {
			return o.runtimeStickyRank(j, now)
		}
		o.rankMu.Lock()
		defer o.rankMu.Unlock()
		return o.runtimeStickyRankOnLocked(j, entry, resident, now)
	}
	var photos []Job
	for _, j := range rows {
		if o.eligibleP1Render(j, now) && slices.Contains(o.chainsFor(j), entry) {
			photos = append(photos, j)
		}
	}
	held := o.p1RenderBatchHolds(photos, resident, now)
	var best *Job
	for i := range rows {
		j := rows[i]
		if j.Status != StatusQueued || held[j.JobID] || !slices.Contains(o.chainsFor(j), entry) {
			continue
		}
		if o.namedModelHeld(j) || (o.breaker != nil && o.breaker.held(j, q.clock.Now())) ||
			o.drained(j, q.clock.Now()) || o.refusalHeld(j, now) {
			continue
		}
		if best == nil || o.preferredOverWithRuntime(j, *best, now, runtimeRank) {
			best = &rows[i]
		}
	}
	return best, nil
}

// renderSeam is one dispatch pass's render channel (QUEUE_PLAN C.4): the
// seam's RenderAdmit when it is also an EntryAdmit (ok), its optional cause
// reader, its optional detail reader (2026-12-10, FINDINGS-card-a-flip-wedge:
// the hold's substance in words beside the cause), and the pass's memo of
// its availability answers (the answer depends on the entry, the executor
// and the priority only, and one pass asks it once per job and entry).
type renderSeam struct {
	ok     bool
	admit  RenderAdmit
	cause  RenderHoldCause
	detail RenderHoldDetail
	memo   map[renderFreeKey]bool
}

type renderFreeKey struct {
	entry, executor string
	priority        int
}

// renderSeamFor reads the seam's render channel for one pass.
func renderSeamFor(seam CardAdmit) renderSeam {
	ra, ok := seam.(RenderAdmit)
	if _, entry := seam.(EntryAdmit); !ok || !entry {
		return renderSeam{}
	}
	rs := renderSeam{ok: true, admit: ra, memo: map[renderFreeKey]bool{}}
	if c, ok := seam.(RenderHoldCause); ok {
		rs.cause = c
	}
	if d, ok := seam.(RenderHoldDetail); ok {
		rs.detail = d
	}
	return rs
}

// free is the pass's RenderEntryFree answer (false without a channel).
func (r renderSeam) free(entry, executor string, priority int) bool {
	if !r.ok {
		return false
	}
	k := renderFreeKey{entry, executor, priority}
	f, seen := r.memo[k]
	if !seen {
		f = r.admit.RenderEntryFree(entry, executor, priority)
		r.memo[k] = f
	}
	return f
}

// causeFor is the chain-hold cause reader for one render job (nil without a
// cause reader: the job is then simply next in order).
func (r renderSeam) causeFor(j Job) func(entry string, priority int) string {
	if !r.ok || r.cause == nil {
		return nil
	}
	return func(entry string, priority int) string {
		return r.cause.RenderHoldCause(entry, j.Executor, priority)
	}
}

// detailFor is the chain-hold detail reader for one render job (nil without
// a detail reader: the hold then names only its cause code; 2026-12-10,
// FINDINGS-card-a-flip-wedge).
func (r renderSeam) detailFor(j Job) func(entry string, priority int) string {
	if !r.ok || r.detail == nil {
		return nil
	}
	return func(entry string, priority int) string {
		return r.detail.RenderHoldDetail(entry, j.Executor, priority)
	}
}

// renderP1Rank is the render tier right after the aged band (operator
// 2026-11-25, "P1 LLM always beats Persona-A", widening the 2026-10-31 coder
// ruling; QUEUE_PLAN C.4): 1 for a render job whose aged band is 1, else 0,
// so at P1 every LLM job goes before a render job and below P1 the kind never
// matters.
func (o *priorityOrderer) renderP1Rank(j Job, now float64) int {
	if j.IsRender() && o.age(j, now) == 1 {
		return 1
	}
	return 0
}

// offerRender offers a picked render job through the render channel: the
// walk over its declared cards in order (offerChain, the LLM walk's one
// implementation) with OfferRender. An accept marks it running on that entry;
// anything else paces it by the refusal cooldown (a render answer names no
// LLM entry hold).
func (q *Queue) offerRender(seam CardAdmit, job *Job, walk func(j Job, entry string) bool) (wire.Dispatched, OfferOutcome, error) {
	d := wire.Dispatched{
		JobID:        job.JobID,
		Subject:      job.Subject,
		Persona:      job.Persona,
		Capability:   job.Capability,
		Priority:     job.Priority, // carried unchanged (INV-queue-4)
		Starved:      q.order.isDue(*job),
		JobKind:      wire.DispatchKindRender,
		Executor:     job.Executor,
		ExternalRef:  job.ExternalRef,
		RenderModel:  job.RenderModel,
		MinVRAMMB:    job.MinVRAMMB,
		HostRAMBytes: job.HostRAMBytes,
	}
	rs := renderSeamFor(seam)
	if !rs.ok || walk == nil {
		return d, OfferRefused, nil // never reached: the selection holds it executor_absent
	}
	out, accepted, _ := offerChain(func(entry string, d wire.Dispatched) OfferOutcome {
		return q.offerLease(rs.admit.OfferRender, entry, d)
	}, walk, *job, job.Chain, d)
	if out == OfferAccepted {
		if _, err := q.markRunning(job.JobID, accepted); err != nil {
			return d, out, err
		}
		q.backoff.reset()
		q.order.clearRefused(job.JobID)
		return d, out, nil
	}
	q.order.noteRefused(job.JobID, float64(q.clock.Now().Unix())+q.order.refusalPark(*job))
	return d, out, nil
}

// RenderStalledSince counts the render jobs failed render_stalled that ended
// at or after since (unix seconds): the metrics' stalled_24h (QUEUE_PLAN §7),
// from the durable rows the retention keeps.
func (q *Queue) RenderStalledSince(since float64) (int, error) {
	var n int
	err := q.store.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind = 'render' AND status = 'error'
		AND error LIKE ? AND finished_ts >= ?`, RenderStalledCode+":%", since).Scan(&n)
	return n, err
}
