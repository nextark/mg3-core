package adapt

import (
	"math"
	"regexp"
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gpumon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// bytesPerMiB is the collector-MiB to schema-bytes conversion factor.
const bytesPerMiB = 1024 * 1024

// mibToBytes converts a nullable MiB metric to bytes. nil, zero and
// negative readings map to 0; overflow is clamped to MaxUint64.
func mibToBytes(v *int64) uint64 {
	if v == nil || *v <= 0 {
		return 0
	}
	if *v > math.MaxUint64/bytesPerMiB {
		return math.MaxUint64
	}
	return uint64(*v) * bytesPerMiB
}

// floatOr0 dereferences a nullable metric; nil/NaN/negative -> 0.
func floatOr0(v *float64) float64 {
	if v == nil || *v != *v || *v < 0 {
		return 0
	}
	return *v
}

// intOr0 dereferences a nullable integer metric; nil/negative -> 0.
func intOr0(v *int64) float64 {
	if v == nil || *v < 0 {
		return 0
	}
	return float64(*v)
}

// cardNumRe finds the model-number token the wall's card ids use
// ("NVIDIA GeForce RTX card-a" -> "card-a", matching config/layout.json).
var cardNumRe = regexp.MustCompile(`[0-9]{3,4}`)

// cardID derives the stable card id from the product name (last 3-4 digit
// model number), falling back to the PCI index. Colliding names get an
// index suffix so ids stay unique.
func cardID(name string, index int, seen map[string]bool) string {
	id := ""
	if runs := cardNumRe.FindAllString(name, -1); len(runs) > 0 {
		id = runs[len(runs)-1]
	}
	if id == "" {
		id = strconv.Itoa(index)
	}
	if seen[id] {
		id = id + "-" + strconv.Itoa(index)
	}
	seen[id] = true
	return id
}

// occupantLabel returns the card's occupant label: the heaviest known
// compute process's name, passed through (trimmed, display-bounded) — never
// a raw PID. Empty when the driver withheld the process inventory.
// (Classified PID→label resolution lives in gpumon.Classifier at fetch
// time; this pure mapper passes the collector-reported name unchanged.)
func occupantLabel(g gpumon.GPU) string {
	if !g.ProcessesKnown {
		return ""
	}
	best := -1
	bestMem := int64(-1)
	for i, p := range g.Processes {
		mem := int64(-1)
		if p.UsedMemMiB != nil && *p.UsedMemMiB > 0 {
			mem = *p.UsedMemMiB
		}
		if mem > bestMem {
			best, bestMem = i, mem
		}
	}
	if best < 0 {
		return ""
	}
	name := g.Processes[best].Name
	if len(name) > 24 { // old _pulse_identity display bound
		name = name[:24]
	}
	return name
}

// FromGPUMon maps one nvidia-smi sample into domain "gpu", one GPUCard per
// device in the collector's (index-sorted) order.
//
// Field mapping:
//
//	gpumon.GPU            state.GPUCard
//	Index/Name -> ID      last 3-4 digit name token, else the index
//	Name                  passthrough
//	UtilPct *float64      value or 0, clamped to [0,100]
//	MemUsedMiB *int64     MemUsed bytes (×1 MiB) or 0
//	MemTotalMiB *int64    MemTotal bytes (×1 MiB) or 0
//	TempC *int64          TempC float or 0
//	PowerDrawW *float64   PowerW or 0
//	heaviest Process.Name Occupant (passthrough, "" when inventory unknown)
//
// Rate fields have no source in gpumon; the wire layer sets TokPerSec/HasModel
// from the gateway's measured generations (FromBackends).
func FromGPUMon(s gpumon.Snapshot) state.GPUStats {
	cards := make([]state.GPUCard, 0, len(s.GPUs))
	seen := make(map[string]bool, len(s.GPUs))
	for _, g := range s.GPUs {
		util := floatOr0(g.UtilPct)
		if util > 100 {
			util = 100
		}
		cards = append(cards, state.GPUCard{
			ID:        cardID(g.Name, g.Index, seen),
			UUID:      g.UUID,
			Name:      g.Name,
			UtilPct:   util,
			MemUsed:   mibToBytes(g.MemUsedMiB),
			MemTotal:  mibToBytes(g.MemTotalMiB),
			TempC:     intOr0(g.TempC),
			PowerW:    floatOr0(g.PowerDrawW),
			TokPerSec: 0,
			CallAvg:   0,
			CallsDone: 0,
			CallsWin:  0,
			Occupant:  occupantLabel(g),
			HasModel:  false,
		})
	}
	return state.GPUStats{Cards: cards}
}
