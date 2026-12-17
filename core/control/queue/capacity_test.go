package queue

// The dispatch capacity gate (INV-execution-1 as amended): a model whose
// backend declares max_concurrent_jobs > 1 admits that many concurrent
// generations on one card, so the queue's dispatch-selection pass takes another
// job onto a busy-but-capable entry while its live load is under the capacity,
// instead of waiting for the entry to be fully free. The capacity is a general
// config-driven model property (ModelForPersonaOn -> Model.MaxConcurrentJobs);
// a model that declares none keeps the serial floor and the old any-occupant
// gate exactly. These tests pin the queue's gate on a deterministic chain and a
// fake EntryLoad seam (fakes only; no live endpoints).

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// concurrentModelsJSON: model-coding declares max_concurrent_jobs 2; model-chat
// declares none (the serial floor).
const concurrentModelsJSON = `{
  "models": {
    "model-coding": {"id": "model-coding", "path": "/var/lib/mg3/models/model-coding.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000,
      "max_concurrent_jobs": 2},
    "model-chat": {"id": "model-chat", "path": "/var/lib/mg3/models/model-chat.gguf",
      "quantization": "Q4_K_XL", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000},
    "model-render": {"id": "model-render", "path": "/var/lib/mg3/models/model-render.gguf",
      "quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1000000,
      "max_concurrent_jobs": 2}
  }
}`

// concurrentPersonasJSON: model-coding (concurrent model) and model-chat (serial),
// each on the single-entry chain. model-render is a SECOND capacity-2 model (a
// different model that also declares concurrency) for the finding-6
// different-model refusal: a model-render job must not be offered onto a busy
// model-coding entry even though both declare capacity 2.
const concurrentPersonasJSON = `{
  "personas": [
    {"persona": "model-coding", "capabilities": ["llm.coding"],
     "model": "model-coding", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3},
    {"persona": "model-chat", "capabilities": ["llm.chat"],
     "model": "model-chat", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3},
    {"persona": "model-render", "capabilities": ["llm.coding"],
     "model": "model-render", "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"],
     "default_priority": 3}
  ]
}`

func newCapacityRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json":   concurrentModelsJSON,
		"cards.json":    cardsJSON,
		"personas.json": concurrentPersonasJSON,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return reg
}

// loadSeam is the fake EntryAdmit + EntryLoad + EntryOccupant seam: busy marks
// the entry, load reports the entry's live occupancy, occupant reports the
// entry's occupying job (its model identity), reg resolves each job's model
// capacity. A busy entry ACCEPTS another job only when the JOB's model admits
// more concurrent generations than the entry's live load AND the occupant runs
// the SAME model (the real listener's capacity-aware accept); a serial model's
// job is Busy on a busy entry. This mirrors the gateway listener's capacity-aware
// accept.
type loadSeam struct {
	busy     map[string]bool
	load     map[string]int
	occupant map[string]string // entry -> occupying jobID ("" = none)
	reg      *config.Registry
	offers   []chainOffer
}

func (s *loadSeam) EntryFree(entry string) bool { return !s.busy[entry] }
func (s *loadSeam) EntryLoad(entry string) int  { return s.load[entry] }
func (s *loadSeam) EntryJob(entry string) (string, bool) {
	id, ok := s.occupant[entry]
	if !ok || id == "" {
		return "", false
	}
	return id, true
}
func (s *loadSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if !s.busy[entry] {
		return OfferAccepted
	}
	// A busy entry takes another job only while the JOB's model admits more
	// concurrent generations than the entry's live load (the real listener's
	// capacity-aware accept); a serial model's job is Busy on a busy entry.
	cap := s.capacityOf(d.Persona)
	if cap > 1 && s.load[entry] < cap {
		return OfferAccepted
	}
	return OfferBusy
}
func (s *loadSeam) Offer(d wire.Dispatched) OfferOutcome { return OfferAccepted }
func (s *loadSeam) Cancel(jobID string) error             { return nil }

// capacityOf resolves the job's persona's model capacity through the registry
// (the same ModelForPersonaOn read the queue's gate uses).
func (s *loadSeam) capacityOf(persona string) int {
	if s.reg == nil {
		return 1
	}
	if m, ok := s.reg.ModelForPersona(persona); ok {
		return m.MaxConcurrentJobs()
	}
	return 1
}

// dispatchLoad runs one dispatch pass against the load seam and returns the
// picked job id ("" when nothing dispatched) and the outcome.
func dispatchLoad(t *testing.T, q *Queue, s *loadSeam) (string, OfferOutcome) {
	t.Helper()
	d, out, err := q.Dispatch(s)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return d.JobID, out
}

// lastLoadEntry returns the entry of the most recent entry-targeted offer.
func lastLoadEntry(t *testing.T, s *loadSeam) string {
	t.Helper()
	if len(s.offers) == 0 {
		t.Fatalf("no entry-targeted offer was made")
	}
	return s.offers[len(s.offers)-1].entry
}

// TestCapacityGateTakesASecondJobOntoABusyButCapableEntry: the concurrent model
// (max_concurrent_jobs 2) admits a 2nd job onto an entry that already runs one
// of the SAME model, while the serial model waits for the entry to be fully
// free. The occupant is a REAL running job of the same model (the gate resolves
// the occupant's model identity from it — finding 6).
func TestCapacityGateTakesASecondJobOntoABusyButCapableEntry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "capacity")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// (a) CONCURRENT model: the entry is busy with one RUNNING model-coding job,
	// load 1 < capacity 2. A 2nd job for the SAME model is admitted onto it.
	occupant := admitQueued(t, q, "service:occupant", "model-coding", 3)
	if _, err := q.markRunning(occupant, entry); err != nil {
		t.Fatalf("markRunning occupant: %v", err)
	}
	seam := &loadSeam{
		busy:     map[string]bool{entry: true},
		load:     map[string]int{entry: 1},
		occupant: map[string]string{entry: occupant},
		reg:      reg,
	}
	j2 := admitQueued(t, q, "service:second", "model-coding", 3)
	if id, out := dispatchLoad(t, q, seam); out != OfferAccepted || id != j2 {
		t.Fatalf("concurrent dispatch = (%s,%v), want (%s, OfferAccepted) onto the busy-but-capable entry", id, out, j2)
	}
	if got := lastLoadEntry(t, seam); got != entry {
		t.Fatalf("dispatched to %q, want %q (the busy-but-capable entry)", got, entry)
	}

	// (b) At capacity: load 2 is NOT under capacity 2 -> the 3rd job waits.
	seam.load[entry] = 2
	j3 := admitQueued(t, q, "service:third", "model-coding", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch at capacity = accepted, want the job to wait (load %d not under capacity)", 2)
	}
	if got := status(t, q, j3); got != StatusQueued {
		t.Fatalf("status at capacity = %v, want queued (never failed/held-forever)", got)
	}
}

// TestCapacityGateRefusesADifferentModelOntoABusyEntry is Reviewer's finding-6
// acceptance: with a model-coding job running and spare capacity, a model-chat job
// (a DIFFERENT model) gets ZERO offers onto the busy entry — the entry's loaded
// model must not be swapped under a running generation. A same-model (model-coding)
// 2nd session IS accepted.
func TestCapacityGateRefusesADifferentModelOntoABusyEntry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "diffmodel")
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A model-coding job is running (the occupant), load 1 < capacity 2.
	occupant := admitQueued(t, q, "service:occupant", "model-coding", 3)
	if _, err := q.markRunning(occupant, entry); err != nil {
		t.Fatalf("markRunning occupant: %v", err)
	}
	seam := &loadSeam{
		busy:     map[string]bool{entry: true},
		load:     map[string]int{entry: 1},
		occupant: map[string]string{entry: occupant},
		reg:      reg,
	}

	// A model-render job (a DIFFERENT capacity-2 model): ZERO offers onto the busy
	// model-coding entry. Both declare capacity 2, so the serial floor does NOT
	// refuse it — only the occupant-model check does (finding 6: no swap under a
	// running generation).
	other := admitQueued(t, q, "service:other", "model-render", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatalf("a different-model (model-render) offer onto a busy model-coding entry = accepted, want refused (finding 6: no swap under a running generation)")
	}
	if got := status(t, q, other); got != StatusQueued {
		t.Fatalf("different-model status = %v, want queued (never offered)", got)
	}
	if len(seam.offers) != 0 {
		t.Fatalf("seam received %d offers, want 0 (a different-model offer is refused before dispatch)", len(seam.offers))
	}

	// A same-model (model-coding) 2nd session IS accepted (spare capacity, same model).
	seam.offers = nil
	same := admitQueued(t, q, "service:same", "model-coding", 3)
	if id, out := dispatchLoad(t, q, seam); out != OfferAccepted || id != same {
		t.Fatalf("same-model dispatch = (%s,%v), want (%s, OfferAccepted) onto the busy-but-capable same-model entry", id, out, same)
	}
}

// TestSerialFloorUnchanged: the serial model (no declared capacity) takes
// NOTHING on a busy entry even with an EntryLoad seam present — the serial
// floor is exactly the old any-occupant gate. Isolated from the concurrent
// cases so no dispatch state carries over.
func TestSerialFloorUnchanged(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "serialfloor")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	seam := &loadSeam{busy: map[string]bool{entry: true}, load: map[string]int{entry: 1}, reg: reg}
	j := admitQueued(t, q, "service:serial", "model-chat", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatal("serial dispatch onto a busy entry = accepted, want the serial floor (capacity 1)")
	}
	if got := status(t, q, j); got != StatusQueued {
		t.Fatalf("serial status = %v, want queued", got)
	}
}

// TestCapacityGateFallsThroughToAFreeEntry: a concurrent model's 2nd job is
// admitted onto the busy entry, but when a LATER chain entry is free the walk
// still prefers the first eligible entry in chain order (preference unchanged).
func TestCapacityGateFallsThroughToAFreeEntry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "capacity2")
	q := newFromStore(reg, store, Options{Clock: clk,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555", "GPU-B"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	first := "card-GPU-11111111-2222-3333-4444-555555555555"

	// The first entry is busy but capable (load 1 < capacity 2) with a RUNNING
	// model-coding occupant (the gate resolves the occupant's model — finding 6):
	// the walk offers it first and accepts there — preference order is unchanged
	// by capacity.
	occupant := admitQueued(t, q, "service:occupant", "model-coding", 3)
	if _, err := q.markRunning(occupant, first); err != nil {
		t.Fatalf("markRunning occupant: %v", err)
	}
	seam := &loadSeam{
		busy:     map[string]bool{first: true},
		load:     map[string]int{first: 1},
		occupant: map[string]string{first: occupant},
		reg:      reg,
	}
	j := admitQueued(t, q, "service:pref", "model-coding", 3)
	if id, out := dispatchLoad(t, q, seam); out != OfferAccepted || id != j {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted)", id, out, j)
	}
	if got := lastLoadEntry(t, seam); got != first {
		t.Fatalf("dispatched to %q, want %q (first eligible entry in chain order)", got, first)
	}
}
