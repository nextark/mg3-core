package config

import (
	"encoding/json"
	"fmt"
	"math"
)

// The job wall-clock bound (INV-config-13).
//
// INV-config-13: cards.json's `queue` block carries the job wall-clock bound
// `job_wall_clock_seconds` beside the band wait windows (INV-config-2) — a
// DISTINCT concept: the band wait windows bound queue WAIT (INV-queue-6) and
// the prepared-lease window bounds a prepared reservation (INV-queue-2); this
// value bounds one job's RUN at the slot boundary (INV-execution-14). It is
// validated at load (a non-integer, non-finite, negative or out-of-range
// value fails the load naming the field) and has exactly one named reader
// (Registry.JobWallClockSeconds, INV-config-6). Absent = the documented
// default; 0 disables the bound. Owner: core/config.

// Job-wall-clock defaults and range (INV-config-13). The bound guards one
// slot run; the maximum rejects unit errors (e.g. milliseconds written as
// seconds) while leaving every realistic generation representable.
const (
	defaultJobWallClockSeconds = 3600
	minJobWallClockSeconds     = 0
	maxJobWallClockSeconds     = 86400
)

// parseJobWallClock reads the queue.job_wall_clock_seconds bound
// (INV-config-13). Absent queue block or absent key takes the documented
// default (3600). A present value must be a finite integer in
// [0, maxJobWallClockSeconds]; anything else fails the load naming the field
// (fail closed at the load boundary — a wrong bound never silently disables
// or inflates the deadline).
func parseJobWallClock(queue json.RawMessage) (int, error) {
	if len(queue) == 0 {
		return defaultJobWallClockSeconds, nil
	}
	var q struct {
		JobWallClockSeconds *json.RawMessage `json:"job_wall_clock_seconds"`
	}
	if err := json.Unmarshal(queue, &q); err != nil {
		return 0, newConfigError("queue.job_wall_clock_seconds", "must be a JSON object")
	}
	if q.JobWallClockSeconds == nil {
		return defaultJobWallClockSeconds, nil
	}
	var v float64
	if err := json.Unmarshal(*q.JobWallClockSeconds, &v); err != nil {
		return 0, newConfigError("queue.job_wall_clock_seconds",
			"must be an integer number of seconds")
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
		return 0, newConfigError("queue.job_wall_clock_seconds",
			"must be a finite integer number of seconds")
	}
	if v < minJobWallClockSeconds || v > maxJobWallClockSeconds {
		return 0, newConfigError("queue.job_wall_clock_seconds", fmt.Sprintf(
			"must be in the range %d..%d (0 disables)", minJobWallClockSeconds, maxJobWallClockSeconds))
	}
	return int(v), nil
}
