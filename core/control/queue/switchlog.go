package queue

import (
	"sort"
	"sync"
)

// The switch log (docs/QUEUE_PLAN.md §7 Packet E, R7): every change of a chain
// entry's loaded runtime since the control process started, kept in memory
// for a day, so the metrics read can say how often each entry reloads and how
// long a switch takes in full. R7: switch costs are measured, never used to
// skip a window; no rule reads this log.
//
// It is fed by observeRank, once per dispatch pass, with what the execution
// plane reports loaded on every entry it knows (the registry's cards and
// remote slots and every chain entry a queued job names), and by the accept
// path (markRunning) with each job an entry accepted. A switch is recorded
// when an entry reports a runtime loaded after it reported another one (or,
// in between, none): a reload of the same runtime after the entry was emptied
// (another claimant held the card) is a switch too. The first observation of
// an entry is its state at control start, never a switch.
//
// Per switch it keeps three moments:
//   - away: the entry's loaded runtime changed away from the old runtime;
//   - loaded: the new runtime was reported loaded;
//   - accept: the first job for the new runtime the entry accepted. On a
//     remote entry the profile switches between jobs, so the accept follows
//     the load; on a local card the job that needs the new runtime is accepted
//     first and the slot then loads it, so that accept (the latest accept of a
//     job for the new runtime since the entry's previous switch) precedes the
//     change away.
//
// A switch's full time (switch_secs) runs from the first of those moments to
// the last: on a remote entry first accept minus the change away (the plan's
// definition), on a local card the time from the accept that triggered the
// switch until the new runtime was loaded. A first job queued only after the
// load did not wait for the switch, so the switch ends at the load (a reload
// with no work waiting is not hours long because the next job came hours
// later). A switch with no accept yet has no full time and counts only as a
// switch.

// switchRecord is one observed switch on one entry.
type switchRecord struct {
	entry    string
	from, to string
	awayAt   float64
	loadedAt float64
	acceptAt float64 // 0 while no job for `to` was accepted
	// fresh: that first job was queued after `to` was loaded, so nothing
	// waited for the switch past the load.
	fresh bool
}

// secs is the switch's full time, and whether it is known (an accept exists).
// A first job queued after the load did not wait for the switch: the switch
// ended at the load, not at a later arrival's accept.
func (r *switchRecord) secs() (float64, bool) {
	if r.acceptAt <= 0 {
		return 0, false
	}
	start := min(r.awayAt, r.acceptAt)
	end := max(r.loadedAt, r.acceptAt)
	if r.fresh {
		end = r.loadedAt
	}
	return end - start, true
}

// pendingAccept is the latest accept on an entry of a job whose runtime there
// is not the loaded one: the job a local card loads its next runtime for.
type pendingAccept struct {
	runtime string
	at      float64
}

// switchLog is the in-memory switch log. Its mutex is taken after rankMu
// (observeRank) and after termMu (markRunning), never the other way round.
type switchLog struct {
	mu sync.Mutex
	// since is when the log started (the control start).
	since float64
	// observed is entry -> the runtime reported loaded at the last pass that
	// read it ("" = none); an entry absent here was never observed.
	observed map[string]string
	// last is entry -> the last non-empty runtime it had loaded, and awayAt
	// when it changed away from it (0 while it is still loaded).
	last   map[string]string
	awayAt map[string]float64
	// pending is entry -> the accept a local card's next switch is for.
	pending map[string]pendingAccept
	// recs are the switches of the last day, oldest first.
	recs []*switchRecord
}

func newSwitchLog(now float64) *switchLog {
	return &switchLog{since: now, observed: map[string]string{}, last: map[string]string{},
		awayAt: map[string]float64{}, pending: map[string]pendingAccept{}}
}

// observe records what one entry reports loaded at one pass.
func (l *switchLog) observe(entry, loaded string, now float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prev, seen := l.observed[entry]
	l.observed[entry] = loaded
	if !seen {
		if loaded != "" {
			l.last[entry] = loaded
		}
		return
	}
	if prev == loaded {
		return
	}
	if prev != "" {
		l.awayAt[entry] = now
	}
	if loaded == "" {
		return
	}
	away := l.awayAt[entry]
	if away == 0 {
		away = now
	}
	rec := &switchRecord{entry: entry, from: l.last[entry], to: loaded, awayAt: away, loadedAt: now}
	if p, ok := l.pending[entry]; ok && p.runtime == loaded {
		rec.acceptAt = p.at
	}
	delete(l.pending, entry)
	l.last[entry] = loaded
	l.awayAt[entry] = 0
	l.recs = append(l.recs, rec)
	l.pruneLocked(now)
}

// accept records that entry accepted a job whose runtime there is runtime
// ("" when the job runs whatever is loaded: it names no switch), queued at
// queuedAt.
func (l *switchLog) accept(entry, runtime string, queuedAt, now float64) {
	if entry == "" || runtime == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.observed[entry] != runtime {
		// The entry does not report the job's runtime loaded: a local card
		// loads it for this job (the next switch's accept).
		l.pending[entry] = pendingAccept{runtime: runtime, at: now}
		return
	}
	for i := len(l.recs) - 1; i >= 0; i-- {
		r := l.recs[i]
		if r.entry != entry {
			continue
		}
		if r.to == runtime && r.acceptAt == 0 {
			r.acceptAt = now
			r.fresh = queuedAt >= r.loadedAt
		}
		return // only the entry's newest switch can still await its accept
	}
}

// pruneLocked drops the records older than the span.
func (l *switchLog) pruneLocked(now float64) {
	cut := 0
	for cut < len(l.recs) && now-l.recs[cut].loadedAt > metricsDaySecs {
		cut++
	}
	if cut > 0 {
		l.recs = append([]*switchRecord(nil), l.recs[cut:]...)
	}
}

// switchStats is one entry's switch figures for the metrics read.
type switchStats struct {
	switches1h, switches24h int
	switchSecs24h           float64
	switchSecsMedian24h     float64
}

// stats answers per-entry figures over the last hour and day, and the set of
// entries the log has observed.
func (l *switchLog) stats(now float64) (map[string]switchStats, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	out := map[string]switchStats{}
	secs := map[string][]float64{}
	for _, r := range l.recs {
		s := out[r.entry]
		s.switches24h++
		if now-r.loadedAt <= metricsHourSecs {
			s.switches1h++
		}
		if v, ok := r.secs(); ok {
			s.switchSecs24h += v
			secs[r.entry] = append(secs[r.entry], v)
		}
		out[r.entry] = s
	}
	for e, vs := range secs {
		s := out[e]
		s.switchSecsMedian24h = median(vs)
		out[e] = s
	}
	entries := make([]string, 0, len(l.observed))
	for e := range l.observed {
		entries = append(entries, e)
	}
	sort.Strings(entries)
	return out, entries
}

// median is the middle value of vs (the mean of the two middle values for an
// even count); 0 for none. vs is sorted in place.
func median(vs []float64) float64 {
	if len(vs) == 0 {
		return 0
	}
	sort.Float64s(vs)
	n := len(vs)
	if n%2 == 1 {
		return vs[n/2]
	}
	return (vs[n/2-1] + vs[n/2]) / 2
}
