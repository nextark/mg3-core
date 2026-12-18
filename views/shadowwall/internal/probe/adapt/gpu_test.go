package adapt

import (
	"math"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gpumon"
)

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }

// mib is one MiB in bytes (untyped for exact comparisons).
const mib = 1024 * 1024

func TestFromGPUMonNormal(t *testing.T) {
	snap := gpumon.Snapshot{GPUs: []gpumon.GPU{
		{
			Index: 0, Name: "DemoCard 1200",
			UtilPct: f64(34.5), MemUsedMiB: i64(7578), MemTotalMiB: i64(32768),
			TempC: i64(61), PowerDrawW: f64(214.2),
			ProcessesKnown: true,
			Processes: []gpumon.Process{
				{PID: 10, Name: "worker", UsedMemMiB: i64(800)},
				{PID: 11, Name: "llama-server", UsedMemMiB: i64(24000)},
			},
		},
		{
			Index: 1, Name: "DemoCard 3400",
			UtilPct: f64(2), MemUsedMiB: i64(1229), MemTotalMiB: i64(24576),
			TempC: i64(47), PowerDrawW: f64(96),
			ProcessesKnown: true,
			Processes:      []gpumon.Process{{PID: 20, Name: "render-svc", UsedMemMiB: i64(1024)}},
		},
	}}
	got := FromGPUMon(snap)
	if len(got.Cards) != 2 {
		t.Fatalf("cards = %d, want 2", len(got.Cards))
	}
	c0 := got.Cards[0]
	if c0.ID != "1200" || c0.Name != "DemoCard 1200" {
		t.Errorf("card0 id/name = %q/%q", c0.ID, c0.Name)
	}
	// MiB -> bytes exactness: 32768 MiB = 32 GiB = 34359738368 bytes.
	if c0.MemTotal != 34359738368 {
		t.Errorf("MemTotal = %d, want 34359738368", c0.MemTotal)
	}
	if c0.MemUsed != 7578*mib {
		t.Errorf("MemUsed = %d, want %d", c0.MemUsed, 7578*mib)
	}
	if c0.UtilPct != 34.5 || c0.TempC != 61 || c0.PowerW != 214.2 {
		t.Errorf("card0 scalars wrong: %+v", c0)
	}
	// Occupant = heaviest process name passthrough (not the first row).
	if c0.Occupant != "llama-server" {
		t.Errorf("Occupant = %q, want llama-server", c0.Occupant)
	}
	// Rate block has no gpumon source: designed empty state.
	if c0.HasModel || c0.TokPerSec != 0 || c0.CallAvg != 0 || c0.CallsDone != 0 || c0.CallsWin != 0 {
		t.Errorf("rate block must be zero/HasModel=false: %+v", c0)
	}
	c1 := got.Cards[1]
	if c1.ID != "3400" || c1.Occupant != "render-svc" {
		t.Errorf("card1 id/occupant = %q/%q", c1.ID, c1.Occupant)
	}
	if c1.MemTotal != 24576*mib {
		t.Errorf("card1 MemTotal = %d, want %d", c1.MemTotal, 24576*mib)
	}
}

func TestFromGPUMonNilOptionals(t *testing.T) {
	got := FromGPUMon(gpumon.Snapshot{GPUs: []gpumon.GPU{{Index: 0, Name: "DemoCard 1200"}}})
	c := got.Cards[0]
	if c.UtilPct != 0 || c.MemUsed != 0 || c.MemTotal != 0 || c.TempC != 0 || c.PowerW != 0 {
		t.Errorf("nil pointer optionals must map to zero: %+v", c)
	}
	if c.HasModel {
		t.Errorf("HasModel = true with no rate block")
	}
	if c.Occupant != "" {
		t.Errorf("Occupant = %q, want \"\" (process inventory unknown)", c.Occupant)
	}
}

func TestFromGPUMonUtilClamp(t *testing.T) {
	got := FromGPUMon(gpumon.Snapshot{GPUs: []gpumon.GPU{
		{Index: 0, Name: "A", UtilPct: f64(150)},
		{Index: 1, Name: "B", UtilPct: f64(-5)},
	}})
	if got.Cards[0].UtilPct != 100 {
		t.Errorf("UtilPct = %v, want clamp to 100", got.Cards[0].UtilPct)
	}
	if got.Cards[1].UtilPct != 0 {
		t.Errorf("UtilPct = %v, want clamp to 0", got.Cards[1].UtilPct)
	}
}

func TestFromGPUMonProcessesUnknown(t *testing.T) {
	// ProcessesKnown=false: the inventory is unavailable — no occupant,
	// even if rows somehow exist.
	got := FromGPUMon(gpumon.Snapshot{GPUs: []gpumon.GPU{{
		Index: 0, Name: "X", ProcessesKnown: false,
		Processes: []gpumon.Process{{PID: 1, Name: "ghost", UsedMemMiB: i64(1)}},
	}}})
	if got.Cards[0].Occupant != "" {
		t.Errorf("Occupant = %q, want \"\" when ProcessesKnown is false", got.Cards[0].Occupant)
	}
}

func TestFromGPUMonEmptyValid(t *testing.T) {
	got := FromGPUMon(gpumon.Snapshot{})
	if len(got.Cards) != 0 {
		t.Errorf("valid-empty sample must map to zero cards, got %d", len(got.Cards))
	}
}

func TestFromGPUMonCardIDFallbackAndCollision(t *testing.T) {
	got := FromGPUMon(gpumon.Snapshot{GPUs: []gpumon.GPU{
		{Index: 0, Name: "Weird Accelerator"},
		{Index: 1, Name: "DemoCard 3400"},
		{Index: 2, Name: "DemoCard 3400"},
	}})
	if got.Cards[0].ID != "0" {
		t.Errorf("digitless name: ID = %q, want \"0\" (index fallback)", got.Cards[0].ID)
	}
	if got.Cards[1].ID != "3400" {
		t.Errorf("ID = %q, want 3400", got.Cards[1].ID)
	}
	if got.Cards[2].ID != "3400-2" {
		t.Errorf("collision ID = %q, want 3400-2", got.Cards[2].ID)
	}
}

func TestFromGPUMonOccupantBounded(t *testing.T) {
	got := FromGPUMon(gpumon.Snapshot{GPUs: []gpumon.GPU{{
		Index: 0, Name: "X", ProcessesKnown: true,
		Processes: []gpumon.Process{{PID: 1, Name: "a-very-long-process-name-beyond-display", UsedMemMiB: i64(1)}},
	}}})
	if len(got.Cards[0].Occupant) > 24 {
		t.Errorf("Occupant = %q, want bounded to 24", got.Cards[0].Occupant)
	}
}

func TestMibToBytes(t *testing.T) {
	if got := mibToBytes(i64(1)); got != 1048576 {
		t.Errorf("1 MiB = %d, want 1048576", got)
	}
	if got := mibToBytes(i64(0)); got != 0 {
		t.Errorf("0 = %d, want 0", got)
	}
	if got := mibToBytes(nil); got != 0 {
		t.Errorf("nil = %d, want 0", got)
	}
	if got := mibToBytes(i64(-3)); got != 0 {
		t.Errorf("negative = %d, want 0", got)
	}
	if got := mibToBytes(i64(1 << 62)); got != math.MaxUint64 {
		t.Errorf("overflow guard = %d, want MaxUint64", got)
	}
}
