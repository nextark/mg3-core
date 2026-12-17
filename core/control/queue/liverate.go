package queue

// The live aggregate decode rate (CORE_REQUESTS 2026-12-10 L316): the rows
// read's per-entry "TOTAL tok/s across the entry's concurrent slots while it
// serves". The gateway feeds one arrived token per chunk; the window — not a
// job table — is the state: every tick stamps the entry, the rate is the
// tokens of the trailing 10 s over the trailing arrival span, and a card that
// stops streaming reads 0 within one window. No EWMA, no stale half-life; the
// aggregate IS the sum of the entry's concurrent slots (every slot's tokens
// stamp the same entry), so a display reads the entry's real current
// throughput instead of reconstructing it from finished generations — a
// mid-stream slot is invisible to finished-only data (the wall's old
// reconstruction summed overlapping FINISHED spans and could not see a slot
// still decoding).

import "sync"

// liveDecodeWindowSecs is the trailing window the rate reads over: tokens
// older than the window have left the state entirely (the window, not a job
// table, is the tracker's state — no terminal hook is needed to clear a job's
// contribution; it expires on its own).
const liveDecodeWindowSecs = 10.0

// LiveRate is the queue's per-entry live aggregate decode tracker. Thread-
// safe; nil-safe (every method on a nil tracker is a no-op / zero read — a
// queue with no tracker wired reads every rate 0, the same nil-seam pattern
// as the render metrics source). The tracker is standalone state: it never
// holds a back-reference to the queue.
type LiveRate struct {
	mu    sync.Mutex
	ticks map[string][]float64 // entry -> arrival stamps, ascending (the clock is monotonic)
}

// NewLiveRate builds an empty tracker.
func NewLiveRate() *LiveRate {
	return &LiveRate{ticks: make(map[string][]float64)}
}

// LiveTokenTick records one arrived token for the entry (the gateway calls it
// per wire.Chunk). An empty entry (a job whose dispatch carried no entry — the
// execution side owns that choice) is not state: nothing is recorded.
func (l *LiveRate) LiveTokenTick(entry string, now float64) {
	if l == nil || entry == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := append(l.ticks[entry], now)
	t = pruneWindowLocked(t, now)
	if len(t) == 0 {
		delete(l.ticks, entry)
		return
	}
	l.ticks[entry] = t
}

// Rate reads the entry's live aggregate decode rate in tokens/s: the tokens
// of the trailing window over the trailing arrival span (now minus the oldest
// in-window token, clamped to the window). While slots stream, the span fills
// the window and the rate converges on the entry's true aggregate tok/s — the
// SUM of its concurrent slots; a card that stops streaming reads 0 within one
// window. A single arrival at the read instant has no span yet: it reads over
// the full window (the conservative rate).
func (l *LiveRate) Rate(entry string, now float64) float64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rateLocked(entry, now)
}

// Rates snapshots every entry with a non-zero trailing-window rate (the rows
// view's live_decode_tps: absent entries are not streaming). A nil tracker
// reads an empty snapshot.
func (l *LiveRate) Rates(now float64) map[string]float64 {
	if l == nil {
		return map[string]float64{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]float64, len(l.ticks))
	for entry := range l.ticks {
		if r := l.rateLocked(entry, now); r > 0 {
			out[entry] = r
		}
	}
	return out
}

// rateLocked prunes the entry's window and reads its rate; the caller holds
// l.mu.
func (l *LiveRate) rateLocked(entry string, now float64) float64 {
	t := pruneWindowLocked(l.ticks[entry], now)
	if len(t) == 0 {
		delete(l.ticks, entry)
		return 0
	}
	l.ticks[entry] = t
	span := now - t[0]
	if span <= 0 {
		span = liveDecodeWindowSecs
	}
	if span > liveDecodeWindowSecs {
		span = liveDecodeWindowSecs
	}
	return float64(len(t)) / span
}

// pruneWindowLocked drops the stamps older than the trailing window (the
// stamps arrive in clock order, so the head of the slice is the oldest).
func pruneWindowLocked(t []float64, now float64) []float64 {
	cut := now - liveDecodeWindowSecs
	i := 0
	for i < len(t) && t[i] < cut {
		i++
	}
	if i > 0 {
		return t[i:]
	}
	return t
}

// SetLiveRateSink wires the queue's live decode-rate tracker: lr receives one
// arrived token per call (the gateway's chunk feed) and the rows view reads
// it back through LiveDecodeRates. The tracker is standalone state — it never
// holds a back-reference to the queue — so the gateway feeds it through this
// seam without one. nil unwires: every rate reads 0 and the view omits the
// field (the SetRenderMetrics nil-seam pattern, metrics.go).
func (q *Queue) SetLiveRateSink(lr *LiveRate) {
	q.liveMu.Lock()
	q.liveRate = lr
	q.liveMu.Unlock()
}

// LiveTokenTick feeds the queue's live decode-rate tracker one arrived token
// for the entry (the stream listener's chunk path). Nil-safe: an unwired
// queue drops the tick — a display feed never blocks a stream.
func (q *Queue) LiveTokenTick(entry string, now float64) {
	q.liveMu.Lock()
	lr := q.liveRate
	q.liveMu.Unlock()
	lr.LiveTokenTick(entry, now) // nil-safe: a nil tracker is a no-op
}

// LiveDecodeRates snapshots the per-entry live aggregate decode rates (the
// rows read's live_decode_tps): only entries with a non-zero trailing-window
// rate appear — absent entries are not streaming. An unwired queue reads an
// empty snapshot (the view omits the field).
func (q *Queue) LiveDecodeRates(now float64) map[string]float64 {
	q.liveMu.Lock()
	lr := q.liveRate
	q.liveMu.Unlock()
	return lr.Rates(now) // nil-safe: a nil tracker reads empty
}
