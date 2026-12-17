package gateway

// GET /v1/queue/rows — the queue's display read (docs/contracts/gateway.md
// "Queue rows read"): who is in the queue and what the last generations
// measured, for a reader that shows them (the queue viewer). It is its own route
// because GET /v1/queue has strict mirrors in running services: its shape stays
// frozen while a display grows here.
//
// A pure projection of the queue's own facts. Subject, capability, model and
// persona are opaque labels, carried and never interpreted; no payload, result
// or message text crosses. Every row carries its persona: a display has to say
// who waits as well as who runs (operator 2026-11-17, the wall's waiting rows
// read "—"; until then the persona was revealed only on a running row).
//
// A running row names the chain entry that accepted it and a queued row the
// hold the last dispatch pass kept it in (operator 2026-11-17: "which one is
// being processed is not being marked"): a remote slot's job holds no lease,
// so the leases alone cannot place it, and a waiting row had no reason.

import (
	"net/http"

	"github.com/nextark/mg3-core/core/control/queue"
)

// recentGenerationsShown is the completed-call window a display averages over
// (the old wall's "AVG n/10 COMPLETED CALLS").
const recentGenerationsShown = 10

// queueRowsResponse is the route's closed shape. Both arrays are always
// present: empty means nothing is queued or nothing was measured.
type queueRowsResponse struct {
	Rows              []queueRowView   `json:"rows"`
	RecentGenerations []generationView `json:"recent_generations"`
	// LiveDecodeTPS is the per-entry live aggregate decode rate (tokens/s)
	// while the entry serves (CORE_REQUESTS 2026-12-10 L316): the trailing
	// window's aggregate of the chunk stream — the SUM across the entry's
	// concurrent slots. Only entries with a non-zero trailing-window rate
	// appear (absent = not streaming, which a wall reads as 0); the field is
	// omitted entirely when nothing streams. A display read: finished-
	// generation data (recent_generations) remains the finished truth.
	LiveDecodeTPS map[string]float64 `json:"live_decode_tps,omitempty"`
}

// queueRowView is one live queue row, in queue order.
type queueRowView struct {
	JobID      string  `json:"job_id"`
	Status     string  `json:"status"`
	Priority   int     `json:"priority"`
	Subject    string  `json:"subject"`
	Capability string  `json:"capability"`
	NamedModel string  `json:"named_model"`
	Persona    string  `json:"persona"`
	QueuedTS   float64 `json:"queued_ts"`
	StartedTS  float64 `json:"started_ts"`
	// Entry: on a running row the chain entry that accepted it; on a queued
	// row the entry its hold names. Empty when there is none.
	Entry string `json:"entry"`
	// Hold: on a queued row the hold the last dispatch pass kept it in, in
	// the queue's hold vocabulary; empty when it is simply next in order,
	// and on every other row.
	Hold string `json:"hold"`
	// HoldDetail: on a queued row whose hold names only a cause code, the
	// hold's substance in words beside it (2026-12-10, FINDINGS-card-1-flip-
	// wedge): the arbiter's refusal message for a lease hold. Empty when the
	// hold names its reason itself, on every running row, and on every row
	// with no hold.
	HoldDetail string `json:"hold_detail"`
	// HoldFacts: on a queued row whose hold carries them, the refusing gate's
	// scalar facts at the refusal second (the capacity gate: live load,
	// ceiling, occupant job ids — operator 2026-12-07: "if it is capacity
	// held you can tell exactly at that exact second in time what was in fact
	// on all three slots"). Empty when no gate recorded facts.
	HoldFacts string `json:"hold_facts"`
	// Kind is llm or render (docs/QUEUE_PLAN.md C.6). A render row's persona
	// is its executor, its named_model is empty, and it carries its model,
	// its media and, while it runs, its executor's last progress report
	// (null otherwise).
	Kind        string        `json:"kind"`
	RenderModel string        `json:"render_model"`
	Media       string        `json:"media"`
	Progress    *progressView `json:"progress"`
}

// progressView is a running render job's last progress report.
type progressView struct {
	Phase     string  `json:"phase"`
	Step      int64   `json:"step"`
	Steps     int64   `json:"steps"`
	Rate      float64 `json:"rate"`
	Unit      string  `json:"unit"`
	UpdatedTS float64 `json:"updated_ts"`
}

// generationView is one measured generation (a projection of its stored
// telemetry row; model and card are the recorded opaque identities).
type generationView struct {
	JobID           string  `json:"job_id"`
	Model           string  `json:"model"`
	Card            string  `json:"card"`
	DecodeTPS       float64 `json:"decode_tps"`
	GeneratedTokens int64   `json:"generated_tokens"`
	FinishedTS      float64 `json:"finished_ts"`
	// The render generation's figures (QUEUE_PLAN C.6): kind llm|render, and
	// for a render generation its executor (the job row's, for the feed's
	// line), its steps and its rate with the rate's unit (it/s or s/it); an
	// LLM generation carries "", 0, 0 and "".
	Kind     string  `json:"kind"`
	Executor string  `json:"executor"`
	Steps    int64   `json:"steps"`
	Rate     float64 `json:"rate"`
	RateUnit string  `json:"rate_unit"`
}

// generationKind is a telemetry row's kind on the wire (a pre-v8 row reads
// llm).
func generationKind(kind string) string {
	if kind == queue.KindRender {
		return queue.KindRender
	}
	return queue.KindLLM
}

// handleQueueRows serves the display read. An unreadable store is a named
// error, never an empty list: nothing queued and nothing readable are different
// facts.
func (s *Server) handleQueueRows(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.queue.LiveRows()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "status_unreported",
			"queue_unreadable",
			"the queue's rows are unreadable; the rows read reports nothing rather than an empty queue")
		return
	}
	gens, err := s.queue.RecentGenerations(recentGenerationsShown)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "status_unreported",
			"telemetry_unreadable",
			"the queue's generation telemetry is unreadable; the rows read reports nothing rather than an empty history")
		return
	}
	waits := s.queue.WaitHolds()
	out := queueRowsResponse{
		Rows:              make([]queueRowView, 0, len(jobs)),
		RecentGenerations: make([]generationView, 0, len(gens)),
	}
	for _, j := range jobs {
		row := queueRowView{
			JobID:      j.JobID,
			Status:     string(j.Status),
			Priority:   j.Priority,
			Subject:    j.Subject,
			Capability: j.Capability,
			NamedModel: j.NamedModel,
			Persona:    j.Persona,
			QueuedTS:   j.QueuedAt,
			StartedTS:  j.StartedAt,
			Kind:       queue.KindLLM,
		}
		if j.IsRender() {
			row.Kind, row.RenderModel, row.Media = queue.KindRender, j.RenderModel, j.Media
		}
		switch j.Status {
		case queue.StatusRunning:
			row.Entry = j.ExecutedEntry
			if j.IsRender() {
				if p, ok, err := s.queue.RenderProgressFor(j.JobID); err == nil && ok {
					row.Progress = &progressView{Phase: p.Phase, Step: p.Step, Steps: p.Steps,
						Rate: p.Rate, Unit: p.Unit, UpdatedTS: p.UpdatedTS}
				}
			}
		case queue.StatusQueued:
			w := waits[j.JobID]
			row.Entry, row.Hold = w.Entry, w.Reason
			row.HoldFacts = w.Facts
			row.HoldDetail = w.Detail
		}
		out.Rows = append(out.Rows, row)
	}
	for _, g := range gens {
		t := g.Timings
		executor := ""
		if g.Kind == queue.KindRender {
			if j, err := s.queue.Get(g.JobID); err == nil {
				executor = j.Executor
			}
		}
		out.RecentGenerations = append(out.RecentGenerations, generationView{
			Executor:        executor,
			JobID:           g.JobID,
			Model:           t.Model,
			Card:            t.Card,
			DecodeTPS:       t.DecodeTPS,
			GeneratedTokens: t.GeneratedTokens,
			FinishedTS:      t.FinishedAt,
			Kind:            generationKind(g.Kind),
			Steps:           g.Steps,
			Rate:            g.Rate,
			RateUnit:        g.RateUnit,
		})
	}
	if rates := s.queue.LiveDecodeRates(float64(s.clock.Now().Unix())); len(rates) > 0 {
		out.LiveDecodeTPS = rates
	}
	writeJSON(w, http.StatusOK, out)
}
