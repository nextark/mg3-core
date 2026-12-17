package gateway

// GET /v1/queue/metrics — the queue's metrics read (docs/contracts/gateway.md
// "Queue metrics read", shared/spec/job-queue-metrics.json, docs/QUEUE_PLAN.md §7
// Packet E): per chain entry how often it switched runtime and what a switch
// cost in full, the measured load times, the time it sat idle with work and
// its standing spell; per band the waits of the last day against the band's
// window; the render lane's figures (zero until the render lane exists).
// Evidence for tuning the windows: no rule reads it (R7). A pure projection
// of the queue's own facts; entry, runtime and job ids are opaque labels.

import (
	"math"
	"net/http"
)

// queueMetricsResponse is the route's closed shape.
type queueMetricsResponse struct {
	Since                 float64            `json:"since"`
	// P1DecisionsSince is when the P1 rotation decision tallies started
	// (CORE_REQUESTS 2026-12-10 L318): the control start the per-entry
	// outcome counters run from. Always present (the stamp always exists).
	P1DecisionsSince        float64            `json:"p1_decisions_since"`
	IdleWithWorkAlarmSecs   int                `json:"idle_with_work_alarm_secs"`
	Entries                 []entryMetricsView `json:"entries"`
	Bands                   []bandMetricsView  `json:"bands"`
	Render                  renderMetricsView  `json:"render"`
	// GenericPersonas: the callers that named a generic (model-key) persona
	// since the control's start (genericpersona.go), to be moved to their own.
	GenericPersonas []genericPersonaUse `json:"generic_personas"`
}

type entryMetricsView struct {
	Entry               string `json:"entry"`
	Loaded              string `json:"loaded"`
	Switches1h          int    `json:"switches_1h"`
	Switches24h         int    `json:"switches_24h"`
	SwitchSecs24h       int64  `json:"switch_secs_24h"`
	LoadMsMedian        map[string]int64 `json:"load_ms_median"`
	SwitchSecsMedian24h int64  `json:"switch_secs_median_24h"`
	IdleWithWorkSecs24h int64  `json:"idle_with_work_secs_24h"`
	IdleWithWorkNow     *idleSpellView   `json:"idle_with_work_now"`
	// P1Decisions is the entry's P1 rotation outcome tally (outcome ->
	// count; the five tallied outcomes). Omitted when the entry has no
	// tally (no P1 activity within the 1 h live-mark bound).
	P1Decisions map[string]int `json:"p1_decisions_24h,omitempty"`
}

// idleSpellView is one standing idle-with-work spell (queue.IdleSpell).
type idleSpellView struct {
	Since    float64 `json:"since"`
	Secs     int64   `json:"secs"`
	JobID    string  `json:"job_id"`
	Priority int     `json:"priority"`
	Hold     string  `json:"hold"`
}

type bandMetricsView struct {
	Band          int   `json:"band"`
	WindowSecs    int   `json:"window_secs"`
	Started24h    int   `json:"started_24h"`
	WaitP50Secs   int64 `json:"wait_p50_secs"`
	WaitP95Secs   int64 `json:"wait_p95_secs"`
	WaitMaxSecs   int64 `json:"wait_max_secs"`
	OverWindow24h int   `json:"over_window_24h"`
}

type renderMetricsView struct {
	SlotsWaiting int `json:"slots_waiting"`
	Running      int `json:"running"`
	Stalled24h   int `json:"stalled_24h"`
}

// roundSecs rounds a measured span to whole units (seconds; milliseconds for loads).
func roundSecs(v float64) int64 { return int64(math.Round(v)) }

// handleQueueMetrics serves the metrics read. An unreadable store is a named
// error, never empty figures.
func (s *Server) handleQueueMetrics(w http.ResponseWriter, r *http.Request) {
	m, err := s.queue.Metrics()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "status_unreported",
			"queue_unreadable",
			"the queue's store is unreadable; the metrics read reports nothing rather than empty figures")
		return
	}
	out := queueMetricsResponse{
		Since:                 m.Since,
		P1DecisionsSince:      m.P1DecisionsSince,
		IdleWithWorkAlarmSecs: m.IdleWithWorkAlarmSecs,
		Entries:               make([]entryMetricsView, 0, len(m.Entries)),
		Bands:                 make([]bandMetricsView, 0, len(m.Bands)),
		Render: renderMetricsView{SlotsWaiting: m.Render.SlotsWaiting, Running: m.Render.Running,
			Stalled24h: m.Render.Stalled24h},
		GenericPersonas: s.generic.snapshot(),
	}
	for _, e := range m.Entries {
		v := entryMetricsView{Entry: e.Entry, Loaded: e.Loaded, Switches1h: e.Switches1h,
			Switches24h: e.Switches24h, SwitchSecs24h: roundSecs(e.SwitchSecs24h),
			LoadMsMedian:        make(map[string]int64, len(e.LoadMsMedian)),
			SwitchSecsMedian24h: roundSecs(e.SwitchSecsMedian24h), IdleWithWorkSecs24h: roundSecs(e.IdleWithWorkSecs24h),
			P1Decisions: e.P1Decisions}
		for rt, ms := range e.LoadMsMedian {
			v.LoadMsMedian[rt] = roundSecs(ms)
		}
		if sp := e.IdleWithWorkNow; sp != nil {
			v.IdleWithWorkNow = &idleSpellView{Since: sp.Since, Secs: roundSecs(e.IdleWithWorkNowSecs),
				JobID: sp.JobID, Priority: sp.Priority, Hold: sp.Hold}
		}
		out.Entries = append(out.Entries, v)
	}
	for _, b := range m.Bands {
		out.Bands = append(out.Bands, bandMetricsView{Band: b.Band, WindowSecs: b.WindowSecs,
			Started24h: b.Started24h, WaitP50Secs: roundSecs(b.WaitP50Secs), WaitP95Secs: roundSecs(b.WaitP95Secs),
			WaitMaxSecs: roundSecs(b.WaitMaxSecs), OverWindow24h: b.OverWindow24h})
	}
	writeJSON(w, http.StatusOK, out)
}
