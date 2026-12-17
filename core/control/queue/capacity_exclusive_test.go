package queue

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// capacity_exclusive_test.go — the capacity gate's occupancy distinction (2026-12-05
// review, Reviewer's finding 6). A busy entry takes another job ONLY when the job's
// model admits more concurrent generations than the entry's live SHAREABLE load.
// An exclusive or unknown occupant takes NOTHING:
//
//   - a seam with NO load evidence (no EntryLoad): the any-occupant gate is the
//     whole gate and the capacity check never fires (the old default load of 0
//     read a busy entry as free-for-a-capacity-two model);
//   - a negative load (the seam reports the occupant exclusive — a render-busy
//     entry, QUEUE_PLAN C.4 — or unknown): no LLM offer goes there.
//
// The positive case (a shareable load under capacity) is already pinned by
// TestCapacityGateTakesASecondJobOntoABusyButCapableEntry.

// noLoadSeam is an EntryAdmit seam with NO EntryLoad: it answers EntryFree but
// carries no load evidence (the serial-seam shape the capacity gate must not
// fire on).
type noLoadSeam struct {
	busy   map[string]bool
	offers []chainOffer
}

func (s *noLoadSeam) EntryFree(entry string) bool { return !s.busy[entry] }
func (s *noLoadSeam) OfferEntry(entry string, d wire.Dispatched) OfferOutcome {
	s.offers = append(s.offers, chainOffer{entry: entry, jobID: d.JobID})
	if !s.busy[entry] {
		return OfferAccepted
	}
	return OfferBusy
}
func (s *noLoadSeam) Offer(d wire.Dispatched) OfferOutcome { return OfferAccepted }
func (s *noLoadSeam) Cancel(jobID string) error             { return nil }

// TestCapacityGateRefusesABusySeamWithoutLoadEvidence is finding 6 case 1: a
// busy entry behind a seam with NO EntryLoad takes NOTHING — the capacity check
// never fires, so a capacity-two model does not offer onto it (the old default
// load of 0 read the busy entry as free).
func TestCapacityGateRefusesABusySeamWithoutLoadEvidence(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "noload")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A busy entry, seam WITHOUT EntryLoad (no load evidence).
	seam := &noLoadSeam{busy: map[string]bool{entry: true}}
	j := admitQueued(t, q, "service:noload", "model-coding", 3) // model-coding declares capacity 2
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if out == OfferAccepted {
		t.Fatalf("dispatch onto a busy seam with no load evidence = accepted (job %s), want the job to wait (capacity gate must not fire without load evidence)", d.JobID)
	}
	if got := status(t, q, j); got != StatusQueued {
		t.Fatalf("status = %v, want queued (never offered)", got)
	}
	if len(seam.offers) != 0 {
		t.Fatalf("seam received %d offers, want 0 (a busy seam without load evidence takes nothing)", len(seam.offers))
	}
}

// TestCapacityGateRefusesAnExclusiveOccupant is finding 6 case 2: a busy entry
// whose load is negative (an exclusive or unknown occupant — a render-busy
// entry) takes NOTHING, even for a capacity-two model.
func TestCapacityGateRefusesAnExclusiveOccupant(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "exclusive")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A busy entry with a NEGATIVE load (exclusive/unknown occupant).
	seam := &loadSeam{busy: map[string]bool{entry: true}, load: map[string]int{entry: -1}, reg: reg}
	j := admitQueued(t, q, "service:exclusive", "model-coding", 3)
	if _, out := dispatchLoad(t, q, seam); out == OfferAccepted {
		t.Fatal("dispatch onto an exclusive-occupant entry = accepted, want the job to wait (a render-busy entry takes no LLM offer)")
	}
	if got := status(t, q, j); got != StatusQueued {
		t.Fatalf("status = %v, want queued", got)
	}
}

// TestCapacityGateAcceptsAShareableOccupantUnderCapacity is the positive
// contrast: a busy entry with a SHAREABLE load under capacity takes a
// capacity-two model's second job (the existing behavior, unchanged).
func TestCapacityGateAcceptsAShareableOccupantUnderCapacity(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := newCapacityRegistry(t)
	store := newTempStore(t, "shareable")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A busy entry with a SHAREABLE load of 1 (under capacity 2) and a RUNNING
	// model-coding occupant (the gate resolves the occupant's model — finding 6).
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
	j := admitQueued(t, q, "service:shareable", "model-coding", 3)
	if id, out := dispatchLoad(t, q, seam); out != OfferAccepted || id != j {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) onto a shareable busy entry under capacity", id, out, j)
	}
}
