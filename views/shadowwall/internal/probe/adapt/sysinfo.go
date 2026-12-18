package adapt

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromSysinfo maps one frozen sysinfo sample ([]probe.Signal) into domain
// "system". Signal names are the frozen probe.Signal* constants; unknown
// names are ignored (forward compatible), matching the store's legacy
// Apply path. Values are already in the schema's units (bytes / percent /
// ratio) — no MiB conversion applies here. Swap and CPU temperature have
// no sysinfo signals and stay zero.
//
// A sample with no signals maps to a valid-empty SystemVitals (the store's
// freshness distinguishes never-published).
func FromSysinfo(sigs []probe.Signal) state.SystemVitals {
	var v state.SystemVitals
	for _, sig := range sigs {
		switch sig.Name {
		case probe.SignalLoad1:
			v.Load1 = clampFloat(sig.Value)
		case probe.SignalLoad5:
			v.Load5 = clampFloat(sig.Value)
		case probe.SignalLoad15:
			v.Load15 = clampFloat(sig.Value)
		case probe.SignalMemTotalBytes:
			v.MemTotal = bytesValue(sig.Value)
		case probe.SignalMemUsedBytes:
			v.MemUsed = bytesValue(sig.Value)
		case probe.SignalCPUPct:
			v.CPUPct = clampFloat(sig.Value)
		case probe.SignalMemAvailBytes:
			// not a schema field (MemUsed covers it); ignored
		}
	}
	return v
}

// bytesValue converts a float byte count to uint64; NaN/negative -> 0.
func bytesValue(v float64) uint64 {
	if v != v || v <= 0 {
		return 0
	}
	return uint64(v)
}
