package queue

// R4 (docs/BATCH_RELEASE_PLAN.md): O31's band window (a job for another model
// waits W(band) behind the loaded model) applies only while the loaded model
// HAS queued work of that band. With none queued, the waiting job is due at
// once — the card does not sit idle with work queued.
//
// TestIdleLoadedModelDoesNotHoldBandWait pins the due-at-once half through the
// real dispatch path (the chain walk's entry gate, entrygate.go): a card
// loading rt.a with NOTHING of rt.a's queued, a P4 job for rt.b. The gate
// skips an entry only while that entry's loaded runtime has queued work of the
// job's aged band or stronger (the `batch` map, built from the pass's queued
// rows); with none, the job takes the entry at once — no W(4) band wait
// stands. The contrast (a queued job of the loaded model in the same band)
// holds the foreign job until its band window: the wait is the batch's, not
// the loaded model's idle.

import (
	"testing"
)

// TestIdleLoadedModelDoesNotHoldBandWait (R4): with nothing of the loaded
// runtime queued, a P4 job for another model is due at once on that card —
// not parked for the P4 band window (3600 s). The loaded model's idleness is
// not a batch, so it holds nobody.
func TestIdleLoadedModelDoesNotHoldBandWait(t *testing.T) {
	t.Parallel()
	// rt.a is loaded on the card, with nothing queued for rt.a.
	f := newGroupFixture(t, "rt.a")
	f.admit("B4", "work.b", 4, "") // a P4 for rt.b, foreign to the loaded rt.a

	// Due at once: it dispatches on the first pass, no band window (W(4)=3600s
	// is far ahead on the clock). If O31's window stood for the loaded model's
	// idleness, the foreign P4 would be held until t0+3600.
	if got := f.next(); got != "B4" {
		t.Fatalf("a P4 for another model with the loaded model IDLE = %q, want it at once (no batch, no band wait)", got)
	}
}

// TestLoadedModelsBatchHoldsAForeignJob is the R4 contrast (the mutation
// proof): with a QUEUED batch of the loaded model in the foreign job's band,
// the foreign job is held behind the whole batch (the batch holds it), not
// dispatched interleaved. The idleness case (TestIdleLoadedModelDoesNotHoldBandWait)
// holds nothing; a real batch holds. Together they pin that the wait is the
// batch's, never the loaded model's idle.
func TestLoadedModelsBatchHoldsAForeignJob(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "rt.a")
	// Two queued jobs of the loaded runtime rt.a (band 4) form the batch; the
	// foreign P4 for rt.b is the same band. While A4a runs, A4b is still
	// queued, so the entry gate defers B4 (rt.a has queued work of B4's band).
	f.admit("A4a", "work.a", 4, "")
	f.admit("A4b", "work.a", 4, "")
	f.admit("B4", "work.b", 4, "")

	// The whole batch runs before the foreign job: A4a, A4b, then B4.
	if got := f.drain(); len(got) != 3 || got[0] != "A4a" || got[1] != "A4b" || got[2] != "B4" {
		t.Fatalf("a queued batch of the loaded model holds the foreign job = %v, want [A4a A4b B4]", got)
	}
}
