// Package oomguard gives a service process its own memory ceiling and OOM
// ranking — "the process dies, not the machine" (operator rule 2026-10-30,
// after mg3-control leaked to 47 GB and the host OOM'd).
//
// Two independent layers:
//
//   - SetLimit (runtime ceiling): debug.SetMemoryLimit makes the Go runtime
//     treat the limit as a hard target — GC runs hot near it and the runtime
//     dies with its own out-of-memory panic rather than growing without bound.
//     A leak becomes a fast, named process death that Restart=always recovers.
//
//   - SetScore (kernel ranking): /proc/self/oom_score_adj raises this
//     process above the neutral 0 band so the kernel OOM killer picks it
//     before sshd (-800), the model servers, or any interactive session.
//
// Both are applied by the process itself at boot, so they survive unit-file
// regenerations and need no root — the values live with the code that owns
// the behaviour. Failure to apply is reported on stderr and never fatal:
// protection must not be able to break service boot.
package oomguard

import (
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
)

// oomScoreAdjustPath is the kernel's per-process OOM ranking knob. Split out
// for tests; production always uses the real procfs file.
var oomScoreAdjustPath = "/proc/self/oom_score_adj"

// SetLimit installs a runtime memory ceiling in bytes and returns the
// previous limit. A non-positive limit leaves the runtime unlimited. The
// limit covers the Go heap plus some runtime overhead; values should stay
// comfortably below the host's free memory so the kernel never needs to
// choose.
func SetLimit(limitBytes int64) int64 {
	if limitBytes <= 0 {
		return debug.SetMemoryLimit(-1)
	}
	return debug.SetMemoryLimit(limitBytes)
}

// SetScore sets the process's OOM ranking in [-1000, 1000]. Higher scores
// are killed sooner; 0 is the neutral default; negative protects. The
// kernel clamps out-of-range values, but this function validates so a
// misconfigured service fails to protect itself loudly instead of silently
// ranking somewhere unexpected.
func SetScore(score int) error {
	if score < -1000 || score > 1000 {
		return fmt.Errorf("oomguard: score %d outside [-1000, 1000]", score)
	}
	if err := os.WriteFile(oomScoreAdjustPath, []byte(strconv.Itoa(score)), 0o644); err != nil {
		return fmt.Errorf("oomguard: set oom_score_adj %d: %w", score, err)
	}
	return nil
}

// Apply installs both protections. Errors are reported on stderr and
// swallowed: a service that cannot rank itself must still boot (the unit's
// Restart= and the host's other defences remain), but never silently.
func Apply(limitBytes int64, oomScoreAdjust int) {
	if prev := SetLimit(limitBytes); limitBytes > 0 {
		_ = prev // first installation; the previous limit is not interesting
	}
	if err := SetScore(oomScoreAdjust); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}
