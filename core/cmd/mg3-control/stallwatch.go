package main

import (
	"fmt"
	"os"
	"runtime/pprof"
	"time"
)

// stallWatch proves, every bound/4, that probe returns (the arbiter's lock can
// be taken). When one probe has not returned within bound the process is
// wedged: onStall runs once and the watch ends. 2026-11-25 18:17-19:06 the
// arbiter lock starved for 49 minutes while /healthz answered ok, and nothing
// restarted the control.
func stallWatch(probe func(), bound time.Duration, onStall func(waited time.Duration), stop <-chan struct{}) {
	tick := time.NewTicker(bound / 4)
	defer tick.Stop()
	for {
		done := make(chan struct{})
		started := time.Now()
		go func() { probe(); close(done) }()
		select {
		case <-done:
		case <-time.After(bound):
			onStall(time.Since(started))
			return
		case <-stop:
			return
		}
		select {
		case <-tick.C:
		case <-stop:
			return
		}
	}
}

// exitWedged writes every goroutine's stack to stderr (the journal: the
// evidence of who held the lock) and exits non-zero, so systemd's
// Restart=always brings a fresh control up.
func exitWedged(waited time.Duration) {
	fmt.Fprintf(os.Stderr, "mg3-control: stall_watch wedged: the arbiter lock was not obtained in %s; dumping goroutines and exiting for a restart\n", waited.Round(time.Second))
	_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
	os.Exit(70)
}
