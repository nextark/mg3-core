package queue

import (
	"math"
	"time"
)

// Reservation backoff (INV-queue-8).
//
// INV-queue-8: reservation backoff is exponential, capped, reset on progress,
// and sleeps only after the refused item's claim is returned; a refused loop
// makes at most one attempt per cap seconds. This replaced an unpaced loop that
// wrote a huge number of ledger lines per second under a fresh better-priority
// demand. The sleep happens at the top of the loop, AFTER the refused item's
// claim was returned.

// BoundedBackoff is an exponential backoff with a hard cap.
type BoundedBackoff struct {
	start float64 // initial backoff, seconds
	cap   float64 // maximum backoff, seconds
	cur   float64 // current backoff, seconds
	last  float64 // wall time of the last attempt, seconds
}

// NewBoundedBackoff builds a backoff from start to cap (seconds).
func NewBoundedBackoff(start, cap float64) *BoundedBackoff {
	if start <= 0 {
		start = 0.25
	}
	if cap <= start {
		cap = start * 20
	}
	return &BoundedBackoff{start: start, cap: cap, cur: start, last: 0}
}

// next returns the backoff to wait before the next attempt and advances the
// exponential toward the cap.
func (b *BoundedBackoff) next() float64 {
	d := b.cur
	b.cur = math.Min(b.cur*2, b.cap)
	return d
}

// record notes an attempt at wall time t and advances toward the cap.
func (b *BoundedBackoff) record(t float64) {
	b.last = t
	b.cur = math.Min(b.cur*2, b.cap)
}

// reset clears the backoff after progress (INV-queue-8).
func (b *BoundedBackoff) reset() { b.cur = b.start }

// waitUntil returns the earliest wall time the next attempt may run, enforcing
// at most one attempt per cap seconds (the paced-loop bound). It is 0 when no
// pacing applies (never attempted).
func (b *BoundedBackoff) waitUntil(now float64) float64 {
	if b.last == 0 {
		return 0
	}
	minNext := b.last + b.cap
	if now < minNext {
		return minNext
	}
	return 0
}

// sleepFor returns the duration to sleep before the next attempt, honoring both
// the exponential value and the one-attempt-per-cap pacing. It is 0 when the
// attempt may run now.
func (b *BoundedBackoff) sleepFor(now float64) time.Duration {
	d := b.next()
	until := b.last + b.cap
	if now < until {
		d = until - now
	}
	if d < 0 {
		d = 0
	}
	return time.Duration(d * float64(time.Second))
}
