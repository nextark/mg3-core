package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// A probe that never returns (a held lock) trips the watch once.
func TestStallWatchTripsOnAProbeThatNeverReturns(t *testing.T) {
	t.Parallel()
	block := make(chan struct{})
	defer close(block)
	tripped := make(chan time.Duration, 1)
	go stallWatch(func() { <-block }, 40*time.Millisecond, func(w time.Duration) { tripped <- w }, nil)
	select {
	case w := <-tripped:
		if w < 40*time.Millisecond {
			t.Fatalf("tripped after %s, before the bound", w)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a probe blocked past the bound never tripped the watch")
	}
}

// A probe that keeps returning never trips it, and the watch keeps probing.
func TestStallWatchStaysQuietWhileTheProbeAnswers(t *testing.T) {
	t.Parallel()
	var probes atomic.Int32
	stop := make(chan struct{})
	tripped := make(chan struct{}, 1)
	go stallWatch(func() { probes.Add(1) }, 40*time.Millisecond, func(time.Duration) { tripped <- struct{}{} }, stop)
	time.Sleep(200 * time.Millisecond)
	close(stop)
	select {
	case <-tripped:
		t.Fatal("an answering probe tripped the watch")
	default:
	}
	if probes.Load() < 3 {
		t.Fatalf("%d probes in 200ms at a 10ms interval: the watch stopped probing", probes.Load())
	}
}
