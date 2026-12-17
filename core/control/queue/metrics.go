package queue

import (
	"log"
	"math"
	"sort"
	"sync"
	"time"
)

// The queue metrics (docs/QUEUE_PLAN.md §7 Packet E; GET /v1/queue/metrics,
// shared/spec/job-queue-metrics.json): how often each entry switches runtime and
// what a switch costs in full, how long each band waits against its window,
// how long entries sat idle with work, and the render lane. The figures are
// evidence for tuning the windows (R7: no rule reads them).

// The metrics' spans, in seconds.
const (
	metricsHourSecs = 3600.0
	metricsDaySecs  = 24 * metricsHourSecs
)

// RenderMetrics is the render lane's part of the metrics (QUEUE_PLAN C.4/C.5):
// executor slots waiting for work, render jobs running, render jobs failed
// render_stalled in the last day. All zero until the render lane exists.
type RenderMetrics struct {
	SlotsWaiting int
	Running      int
	Stalled24h   int
}

// RenderMetricsSource is the seam Packet C's render lane (gateway RenderLane)
// fills through SetRenderMetrics. Until then no source is set and the render
// block reads zero.
type RenderMetricsSource interface {
	RenderMetrics() RenderMetrics
}

// EntryMetrics is one chain entry's figures.
type EntryMetrics struct {
	Entry string
	// Loaded is the runtime the execution plane reports loaded now ("" none).
	Loaded string
	// Switches1h / Switches24h count the switches recorded in the span;
	// SwitchSecs24h sums their full times and SwitchSecsMedian24h is the
	// median full time (switches with no accept yet have none).
	Switches1h, Switches24h int
	SwitchSecs24h           float64
	SwitchSecsMedian24h     float64
	// LoadMsMedian is the median measured load time per runtime on this entry
	// (job_telemetry.switch_ms of the generations that loaded their backend).
	LoadMsMedian map[string]float64
	// IdleWithWorkSecs24h is the time spent idle with work in the last day;
	// IdleWithWorkNow is the standing spell (nil when none) and
	// IdleWithWorkNowSecs its age at the read.
	IdleWithWorkSecs24h float64
	IdleWithWorkNow     *IdleSpell
	IdleWithWorkNowSecs float64
	// P1Decisions is the entry's P1 rotation outcome tally (CORE_REQUESTS
	// 2026-12-10 L318): outcome -> count over the five tallied outcomes
	// (continue, tool_gap, cross_ready, due, rotate). Like the band table's
	// windows the bound is the 1 h live-mark prune — an entry with no P1
	// activity within the hour reads absent (nil, omitted from the read).
	// Nil = no tally for this entry.
	P1Decisions map[string]int
}

// BandMetrics is one band's waits over the last day: started_ts - queued_ts
// of the jobs started in it that the store still holds.
type BandMetrics struct {
	Band, WindowSecs int
	Started24h       int
	WaitP50Secs      float64
	WaitP95Secs      float64
	WaitMaxSecs      float64
	OverWindow24h    int
}

// Metrics is the whole read.
type Metrics struct {
	// Since is when the in-memory figures (switches, idle spells) started:
	// the control start.
	Since float64
	// P1DecisionsSince is when the P1 rotation decision tallies started
	// (CORE_REQUESTS 2026-12-10 L318): the control start the per-entry
	// outcome counters run from (the same construction clock as Since).
	P1DecisionsSince float64
	// IdleWithWorkAlarmSecs is the alarm a spell is weighed against
	// (queue.idle_with_work_alarm_secs), so a reader holds no number of its
	// own.
	IdleWithWorkAlarmSecs int
	Entries               []EntryMetrics
	Bands                 []BandMetrics
	Render                RenderMetrics
}

// metricsState is the queue's metrics-side state: the render seam and the
// daily line's day.
type metricsState struct {
	mu     sync.Mutex
	render RenderMetricsSource
	day    string // the local date the daily line last saw ("" before the first pass)
	loc    *time.Location
	logf   func(format string, args ...any)
}

// SetRenderMetrics wires the render lane's figures (Packet C). nil unwires.
func (q *Queue) SetRenderMetrics(src RenderMetricsSource) {
	q.metrics.mu.Lock()
	q.metrics.render = src
	q.metrics.mu.Unlock()
}

func (q *Queue) renderMetrics() RenderMetrics {
	q.metrics.mu.Lock()
	src := q.metrics.render
	q.metrics.mu.Unlock()
	if src == nil {
		return RenderMetrics{}
	}
	return src.RenderMetrics()
}

// Metrics answers the metrics read. An unreadable store is an error, never
// empty figures.
func (q *Queue) Metrics() (Metrics, error) {
	now := float64(q.clock.Now().Unix())
	bands, err := q.bandMetrics(now)
	if err != nil {
		return Metrics{}, err
	}
	loads, err := q.store.loadMsMedians()
	if err != nil {
		return Metrics{}, err
	}
	sw, observed := q.order.switches.stats(now)
	idleSecs := q.idle.secs24h(now)
	spells := map[string]IdleSpell{}
	for _, s := range q.idle.current() {
		spells[s.Entry] = s
	}
	set := map[string]bool{}
	for _, e := range q.order.knownEntries() {
		set[e] = true
	}
	for _, e := range observed {
		set[e] = true
	}
	for e := range spells {
		set[e] = true
	}
	entries := make([]string, 0, len(set))
	for e := range set {
		entries = append(entries, e)
	}
	sort.Strings(entries)
	m := Metrics{Since: q.order.switches.since, IdleWithWorkAlarmSecs: q.reg.IdleWithWorkAlarmSecs(),
		Bands: bands, Render: q.renderMetrics(), Entries: make([]EntryMetrics, 0, len(entries))}
	if q.order.p1 != nil {
		m.P1DecisionsSince = q.order.p1.decisionsSince
	}
	for _, e := range entries {
		s := sw[e]
		em := EntryMetrics{Entry: e, Loaded: q.order.profiles.EntryProfile(e),
			Switches1h: s.switches1h, Switches24h: s.switches24h,
			SwitchSecs24h: s.switchSecs24h, SwitchSecsMedian24h: s.switchSecsMedian24h,
			LoadMsMedian: loads[e], IdleWithWorkSecs24h: idleSecs[e]}
		if em.LoadMsMedian == nil {
			em.LoadMsMedian = map[string]float64{}
		}
		if q.order.p1 != nil {
			em.P1Decisions = q.order.p1.decisionTallies(e, now)
		}
		if sp, ok := spells[e]; ok {
			em.IdleWithWorkNow = &sp
			em.IdleWithWorkNowSecs = max(now-sp.Since, 0)
		}
		m.Entries = append(m.Entries, em)
	}
	return m, nil
}

// bandMetrics reads the waits of the jobs started in the last day, per band,
// against each band's window. Every band 1..5 is present.
func (q *Queue) bandMetrics(now float64) ([]BandMetrics, error) {
	waits, err := q.store.startedWaits(now - metricsDaySecs)
	if err != nil {
		return nil, err
	}
	out := make([]BandMetrics, 0, 5)
	for band := 1; band <= 5; band++ {
		w := waits[band]
		b := BandMetrics{Band: band, WindowSecs: q.bw.BandWaitSecs(band), Started24h: len(w)}
		if len(w) > 0 {
			sort.Float64s(w)
			b.WaitP50Secs = nearestRank(w, 50)
			b.WaitP95Secs = nearestRank(w, 95)
			b.WaitMaxSecs = w[len(w)-1]
			for _, v := range w {
				if v > float64(b.WindowSecs) {
					b.OverWindow24h++
				}
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// nearestRank is the p-th percentile of sorted vs by the nearest-rank rule.
func nearestRank(vs []float64, p float64) float64 {
	i := int(math.Ceil(p/100*float64(len(vs)))) - 1
	return vs[min(max(i, 0), len(vs)-1)]
}

// startedWaits answers band -> the waits (started_ts - queued_ts, seconds) of
// the jobs started at or after from.
func (s *store) startedWaits(from float64) (map[int][]float64, error) {
	rows, err := s.db.Query(`SELECT priority, started_ts - queued_ts FROM jobs
		WHERE started_ts IS NOT NULL AND started_ts >= ? AND queued_ts IS NOT NULL AND queued_ts > 0`, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int][]float64{}
	for rows.Next() {
		var band int
		var wait float64
		if err := rows.Scan(&band, &wait); err != nil {
			return nil, err
		}
		out[band] = append(out[band], max(wait, 0))
	}
	return out, rows.Err()
}

// loadMsMedians answers card -> runtime -> the median measured load time of
// the stored generations that loaded their backend (switch_ms > 0; the
// telemetry's card is the chain entry that ran it).
func (s *store) loadMsMedians() (map[string]map[string]float64, error) {
	rows, err := s.db.Query(`SELECT card, model, switch_ms FROM job_telemetry
		WHERE switch_ms > 0 AND card IS NOT NULL AND model IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vals := map[string]map[string][]float64{}
	for rows.Next() {
		var card, model string
		var ms float64
		if err := rows.Scan(&card, &model, &ms); err != nil {
			return nil, err
		}
		if vals[card] == nil {
			vals[card] = map[string][]float64{}
		}
		vals[card][model] = append(vals[card][model], ms)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]float64, len(vals))
	for card, byModel := range vals {
		out[card] = make(map[string]float64, len(byModel))
		for model, ms := range byModel {
			out[card][model] = median(ms)
		}
	}
	return out, nil
}

// dailyTick writes the queue_daily line at the first pass after local
// midnight: the day's switches and their full time, the band waits over
// their window, the time entries sat idle with work and the render jobs that
// stalled, so the windows can be tuned from evidence. The first pass after
// the control start only notes the day.
func (q *Queue) dailyTick() {
	now := q.clock.Now()
	q.metrics.mu.Lock()
	loc := q.metrics.loc
	if loc == nil {
		loc = time.Local
	}
	day := now.In(loc).Format(time.DateOnly)
	prev := q.metrics.day
	q.metrics.day = day
	logf := q.metrics.logf
	q.metrics.mu.Unlock()
	if prev == "" || prev == day {
		return
	}
	if logf == nil {
		logf = log.Printf
	}
	m, err := q.Metrics()
	if err != nil {
		logf("queue_daily day=%s error=%q", prev, err.Error())
		return
	}
	var switches, overWindow int
	var switchSecs, idleSecs float64
	for _, e := range m.Entries {
		switches += e.Switches24h
		switchSecs += e.SwitchSecs24h
		idleSecs += e.IdleWithWorkSecs24h
	}
	for _, b := range m.Bands {
		overWindow += b.OverWindow24h
	}
	logf("queue_daily day=%s switches=%d switch_secs=%d over_window=%d idle_with_work_secs=%d stalled=%d",
		prev, switches, int64(math.Round(switchSecs)), overWindow, int64(math.Round(idleSecs)), m.Render.Stalled24h)
}
