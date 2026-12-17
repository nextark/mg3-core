package queue

import "time"

// Clock is the injected time source the queue ages on and backs off from
// (INV-queue-5, INV-queue-8). It is a small interface so tests can drive a
// deterministic fake clock and the hot path never sleeps on real time.
//
// The queue is the clock-owner package for aging and TTL; the wall clock is
// created here and injected elsewhere.
type Clock interface {
	// Now returns the current wall-clock time.
	Now() time.Time
	// Since returns the duration elapsed since t (t in the past).
	Since(t time.Time) time.Duration
}

// realClock is the production clock: it delegates to time.
type realClock struct{}

// Now implements Clock.
func (realClock) Now() time.Time { return time.Now() }

// Since implements Clock.
func (realClock) Since(t time.Time) time.Duration { return time.Since(t) }

// newClock returns the real wall-clock clock.
func newClock() Clock { return realClock{} }

// fakeClock is an injectable, monotonic clock for tests. It is defined in the
// production package so both the queue and its tests can share one value; the
// test package re-derives its own copy where it needs finer control.
type fakeClock struct {
	now time.Time
}

// NewFakeClock returns a fake clock anchored at t.
func NewFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t} }

// Now implements Clock.
func (c *fakeClock) Now() time.Time { return c.now }

// Since implements Clock.
func (c *fakeClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

// Advance moves the fake clock forward by d and returns the receiver for chaining.
func (c *fakeClock) Advance(d time.Duration) *fakeClock {
	c.now = c.now.Add(d)
	return c
}
