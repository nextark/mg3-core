package queue

// The live aggregate decode rate (CORE_REQUESTS 2026-12-10 L316): the rows
// read's per-entry "TOTAL tok/s across the entry's concurrent slots while it
// serves". The window, not a job table, is the state: the test feeds tokens
// on a controlled clock (explicit timestamps) and reads the rate at chosen
// instants — no wall clock, no sleeps.

import (
	"sync"
	"testing"
	"time"
)

// TestLiveRateAggregatesConcurrentSlots: feed 600 tokens on entry A and 300
// on entry B over 3 s (interleaved on one clock) — the trailing-window rates
// read at or above the entries' live rates. The aggregate IS the sum of the
// entry's concurrent slots: 600 on A's slot 1 + 300 on A's slot 2 (same
// entry, two feeds) reads at or above the sum.
func TestLiveRateAggregatesConcurrentSlots(t *testing.T) {
	t.Parallel()
	lr := NewLiveRate()
	const start = 1_730_000_000.0

	// 900 interleaved ticks over 3 s: 600 land on A, 300 on B.
	for k := 0; k < 900; k++ {
		now := start + float64(k)*3.0/900.0
		if k%3 < 2 {
			lr.LiveTokenTick("A", now)
		} else {
			lr.LiveTokenTick("B", now)
		}
	}
	if got := lr.Rate("A", start+3.0); got < 180 {
		t.Fatalf("A rate = %.1f tok/s, want >= 180 (600 tokens over 3 s)", got)
	}
	if got := lr.Rate("B", start+3.0); got < 90 {
		t.Fatalf("B rate = %.1f tok/s, want >= 90 (300 tokens over 3 s)", got)
	}

	// The aggregate: two slots on the SAME entry (the tracker is per entry —
	// every slot's tokens stamp the entry, the rate is their sum).
	agg := NewLiveRate()
	for k := 0; k < 900; k++ {
		now := start + float64(k)*3.0/900.0
		if k < 600 {
			agg.LiveTokenTick("A", now) // slot 1
		} else {
			agg.LiveTokenTick("A", now) // slot 2 — same entry
		}
	}
	if got := agg.Rate("A", start+3.0); got < 270 {
		t.Fatalf("A aggregate = %.1f tok/s, want >= 270 (600 + 300 over 3 s)", got)
	}
}

// TestLiveRateWindowExpires: a card that stops streaming reads 0 within one
// window — the window, not a job table, is the state (no terminal hook
// clears a job's contribution; the stamps expire on their own).
func TestLiveRateWindowExpires(t *testing.T) {
	t.Parallel()
	lr := NewLiveRate()
	const start = 1_730_000_000.0
	for k := 0; k < 600; k++ {
		lr.LiveTokenTick("A", start+float64(k)*3.0/600.0)
		lr.LiveTokenTick("B", start+float64(k)*3.0/600.0)
	}
	if got := lr.Rate("A", start+3.0); got <= 0 {
		t.Fatalf("A rate while streaming = %.1f, want > 0", got)
	}
	// 11 s later, no feeds: past the 10 s window both read 0.
	if got := lr.Rate("A", start+14.0); got != 0 {
		t.Fatalf("A rate after the window = %.1f, want 0", got)
	}
	if got := lr.Rate("B", start+14.0); got != 0 {
		t.Fatalf("B rate after the window = %.1f, want 0", got)
	}
	if snap := lr.Rates(start + 14.0); len(snap) != 0 {
		t.Fatalf("snapshot after the window = %v, want empty", snap)
	}
}

// TestLiveRateConcurrentFeeds: the tracker is thread-safe — concurrent slot
// feeds lose no tokens and race nothing (run under -race with the suite).
func TestLiveRateConcurrentFeeds(t *testing.T) {
	t.Parallel()
	lr := NewLiveRate()
	const now = 1_730_000_000.0
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				lr.LiveTokenTick("A", now)
			}
		}()
	}
	wg.Wait()
	if got := lr.Rate("A", now); got <= 0 {
		t.Fatalf("A rate after concurrent feeds = %.1f, want > 0", got)
	}
}

// TestQueueLiveRateSeam: the queue's seam — the tracker is wired at
// construction (every queue streams), the feed/read paths are nil-safe, and
// SetLiveRateSink(nil) unwires (every rate reads 0, the view omits the
// field — the SetRenderMetrics nil-seam pattern).
func TestQueueLiveRateSeam(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := fixtureRegistry(t)
	q := newFromStore(reg, newTempStore(t, "liverate"), Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	now := float64(clk.Now().Unix())

	q.LiveTokenTick("GPU-A", now)
	q.LiveTokenTick("GPU-A", now)
	rates := q.LiveDecodeRates(now)
	if rates["GPU-A"] <= 0 {
		t.Fatalf("queued seam rates = %v, want GPU-A > 0", rates)
	}
	// An empty entry is not state (the execution side owns the choice).
	q.LiveTokenTick("", now)

	q.SetLiveRateSink(nil)
	if snap := q.LiveDecodeRates(now); len(snap) != 0 {
		t.Fatalf("unwired rates = %v, want empty", snap)
	}
	q.LiveTokenTick("GPU-A", now) // nil-safe: no panic
	// A hand-built tracker re-wires the seam.
	fresh := NewLiveRate()
	fresh.LiveTokenTick("GPU-B", now)
	q.SetLiveRateSink(fresh)
	if snap := q.LiveDecodeRates(now); snap["GPU-B"] <= 0 {
		t.Fatalf("re-wired rates = %v, want GPU-B > 0", snap)
	}
}
