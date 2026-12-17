package queue

import (
	"testing"
	"time"
)

//  / W4 count pin : cas re-reads the transitioned
// row to hand the caller the resulting Job, and it used to take the FULL row
// (findByID, the row with its payload/error/result blobs) — for a caller whose
// only use of the returned row is the light fields (the status the terminal
// paths report, the source identity the breaker keys on, the turn-end and
// entry-outcome anchors, the prepared receipt's job id / status / priority).
// The blobs are the row's heaviest bytes (a megabyte-class request payload:
// a full point read of such a row costs ~759 us against ~28 us for a light
// read, measured on this store) and they are written by the very transition
// that just proved itself in the rowcount, so re-reading them is work nobody
// uses. The re-read now takes findLightByID (the scanColumns row, no blobs).
//
// The store counts full (blob) reads in fullRowReads (Queue.FullRowReads); a
// light by-id read is, by construction, not one. This pin drives ONE job
// through its two transition-bearing writes (the dispatch accept and the
// completion) and counts the full-row reads the lifecycle makes:
//
//   - AFTER: 1 — the offer's own full read (selectFull, the payload that
//     rides wire.Dispatched), a legit blob use; both cas re-reads are light.
//   - BEFORE: 3 — that same offer read PLUS the accept's cas re-read and the
//     terminal's cas re-read, each re-reading the row with its blobs.
//
// Count-based (not allocation or time based), so it holds under -race as
// well. It fails on the old code, where the two cas re-reads each took the
// full row (3 full reads, not 1).
func TestCasRereadIsLight(t *testing.T) {
	reg := fixtureRegistry(t)
	st := newTempStore(t, "caslightpin")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{"A", "B"} }})
	t.Cleanup(func() { _ = q.Close() })

	id := admitQueued(t, q, "svc:caslight", "model-coding", 3)
	base := q.FullRowReads()

	// the dispatch accept: the pass offers the pick and, on accept, writes
	// queued -> running (markRunning's cas).
	if _, out, err := q.Dispatch(&countingSeam{accept: true}); err != nil || out != OfferAccepted {
		t.Fatalf("Dispatch: out=%v err=%v (want the accept)", out, err)
	}
	// the completion: the terminal done write (completeWith's cas).
	if _, err := q.Complete(id, map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}

	if n := q.FullRowReads() - base; n != 1 {
		t.Fatalf("one job's transition-bearing writes (the dispatch accept + the completion) made %d full-row reads; the lifecycle's ONLY blob read is the offer's own (selectFull — the payload that rides wire.Dispatched), and the two cas transition re-reads must be light (findLightByID); before the fix this was 3 (the offer read + the accept + the terminal)", n)
	}
}
