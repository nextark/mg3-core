// Package probe defines the source interface for the shadow-wall's data
// feeds (PLAN.md Architecture). Probes are off the render path: each runs
// on its own interval and publishes typed signals; an error marks the
// source stale and never crashes the wall.
package probe

import (
	"context"
	"time"
)

// Signal names published by the system probe. The state store maps them
// into typed snapshots; unknown names are ignored (forward compatible).
const (
	SignalLoad1         = "load1"
	SignalLoad5         = "load5"
	SignalLoad15        = "load15"
	SignalMemTotalBytes = "mem_total_bytes"
	SignalMemUsedBytes  = "mem_used_bytes"
	SignalMemAvailBytes = "mem_available_bytes"
	SignalCPUPct        = "cpu_pct"
)

// Signal is one measured sample. Value carries bytes, percent, or ratio
// depending on Name; At is the sample time.
type Signal struct {
	Name  string
	Value float64
	At    time.Time
}

// Probe is one data source with its own cadence and failure semantics
// (PLAN.md): Collect returning an error marks the source stale.
type Probe interface {
	ID() string
	Interval() time.Duration
	Collect(ctx context.Context) ([]Signal, error)
}
