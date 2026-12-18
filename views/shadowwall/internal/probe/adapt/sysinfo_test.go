package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromSysinfoNormal(t *testing.T) {
	// The frozen probe emits bytes in signal values (float64 carrier).
	sigs := []probe.Signal{
		{Name: probe.SignalLoad1, Value: 4.2},
		{Name: probe.SignalLoad5, Value: 5.1},
		{Name: probe.SignalLoad15, Value: 5.8},
		{Name: probe.SignalMemTotalBytes, Value: 64 * 1024 * 1024 * 1024},
		{Name: probe.SignalMemUsedBytes, Value: 41 * 1024 * 1024 * 1024},
		{Name: probe.SignalMemAvailBytes, Value: 23 * 1024 * 1024 * 1024},
		{Name: probe.SignalCPUPct, Value: 23.5},
	}
	got := FromSysinfo(sigs)
	if got.Load1 != 4.2 || got.Load5 != 5.1 || got.Load15 != 5.8 {
		t.Errorf("loads wrong: %+v", got)
	}
	if got.MemTotal != 64<<30 || got.MemUsed != 41<<30 {
		t.Errorf("mem bytes wrong: MemTotal=%d MemUsed=%d", got.MemTotal, got.MemUsed)
	}
	if got.CPUPct != 23.5 {
		t.Errorf("CPUPct = %v, want 23.5", got.CPUPct)
	}
	// Swap and CPU temp have no sysinfo signals: zero, never fabricated.
	if got.SwapUsed != 0 || got.SwapTotal != 0 || got.CPUTempC != 0 {
		t.Errorf("unsourced fields must stay zero: %+v", got)
	}
}

func TestFromSysinfoUnknownSignalsIgnored(t *testing.T) {
	got := FromSysinfo([]probe.Signal{
		{Name: "future_metric", Value: 99},
		{Name: probe.SignalLoad1, Value: 1},
	})
	if got.Load1 != 1 {
		t.Errorf("Load1 = %v, want 1", got.Load1)
	}
	if got.CPUPct != 0 {
		t.Errorf("unknown signals must not leak into known fields: %+v", got)
	}
}

func TestFromSysinfoEmptyValid(t *testing.T) {
	// A first Collect run may legitimately carry no CPU% sample; an empty
	// sample is valid-empty, distinct from never-published (freshness).
	got := FromSysinfo(nil)
	if got != (state.SystemVitals{}) {
		t.Errorf("empty sample must map to the zero vitals, got %+v", got)
	}
}

func TestFromSysinfoNegativeClamp(t *testing.T) {
	got := FromSysinfo([]probe.Signal{
		{Name: probe.SignalMemUsedBytes, Value: -5},
		{Name: probe.SignalCPUPct, Value: -1},
	})
	if got.MemUsed != 0 || got.CPUPct != 0 {
		t.Errorf("negatives must clamp to 0: %+v", got)
	}
}
