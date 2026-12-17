package queue

// INV-queue-12 internal: store/heap lock ordering.
//
// The dispatch-heap liveness read completes in ONE acquisition before the store
// write is taken, and the store receives a plain membership copy (never a
// callback that re-takes the heap lock). An unreadable heap reports an error so
// Recover fails closed (INV-queue-12): every row is read as live, nothing is
// released, and the slot stays fenced. These exercise the unexported liveHeap
// and store.Recover, not reachable from the external test package.

import (
	"testing"
	"time"
)

// TestInv12SnapshotIsOneReadThenRelease: snapshot takes a single read
// acquisition, releases it, and hands back an immutable copy. The proof that
// the read completed (and the lock is free) is that write add/remove succeed
// afterwards without blocking — if snapshot had left its RLock held, a write
// add/remove would deadlock. The proof that the copy is one-shot is that later
// heap mutations do not change it.
func TestInv12SnapshotIsOneReadThenRelease(t *testing.T) {
	h := newLiveHeap()
	h.add("a")
	h.add("b")

	set, err := h.snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(set) != 2 || !set["a"] || !set["b"] {
		t.Fatalf("snapshot copy = %+v, want {a:true b:true} (plain membership copy)", set)
	}

	// If snapshot's single read were still held, these write ops could not
	// acquire the lock. Their success proves the read completed and released.
	h.add("c")
	h.remove("a")

	// The returned copy is one-shot: taken at snapshot time, immune to the
	// mutations above. The caller can hold it across any store write it likes.
	if len(set) != 2 || !set["a"] || !set["b"] || set["c"] {
		t.Fatalf("snapshot copy mutated by later heap ops: %+v", set)
	}
}

// TestInv12SnapshotUnreadableReturnsError: an unreadable heap fails the read so
// the caller cannot treat any id as live.
func TestInv12SnapshotUnreadableReturnsError(t *testing.T) {
	h := &liveHeap{unreadable: true, ids: map[string]bool{"x": true}}
	set, err := h.snapshot()
	if err == nil {
		t.Fatal("unreadable snapshot must return ErrHeapUnreadable")
	}
	if set != nil {
		t.Fatalf("unreadable snapshot set = %+v, want nil (no ids leaked)", set)
	}
}

// TestInv12ReadableReplaysAndCasExpires: with a readable heap, Recover uses the
// plain membership copy — a prepared row already live in the heap is de-duped
// (Skipped), and a prepared row not live is CAS-expired past the window. The
// CAS-expire (a store write) runs only after the heap read returned.
func TestInv12ReadableReplaysAndCasExpires(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	base := time.Unix(1_730_000_000, 0)
	clk := NewFakeClock(base.Add(1801 * time.Second)) // past the prepared window
	q := newRecoverHarness(t, clk, reg)

	live := admitCoding(t, q, "service:live", "model-coding", 3)
	stale := admitCoding(t, q, "service:stale", "model-coding", 3)

	// Park both as prepared; only `live` is still live in the heap.
	for _, id := range []string{live, stale} {
		if _, err := q.store.db.Exec(`UPDATE jobs SET status='prepared', queued_ts=? WHERE job_id=?`,
			float64(base.Unix()), id); err != nil {
			t.Fatalf("set prepared: %v", err)
		}
	}
	q.heap.add(live) // the process still holds this one live

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if len(res.Skipped) != 1 || res.Skipped[0].JobID != live {
		t.Fatalf("dedup Skipped = %+v, want [%s] (in-heap prepared is live)", res.Skipped, live)
	}
	if len(res.Expired) != 1 || res.Expired[0].JobID != stale {
		t.Fatalf("Expired = %+v, want [%s] (not-live prepared past window is CAS-expired)", res.Expired, stale)
	}
	if len(res.Prepared) != 0 {
		t.Fatalf("Prepared = %+v, want empty", res.Prepared)
	}

	// The CAS-expired row is marked (never deleted); the store write ran after
	// the heap membership test, which returned a plain copy — never a callback.
	j, ok, cerr := q.store.findByID(stale)
	if err != nil || !ok {
		t.Fatalf("expired row must persist: find err=%v ok=%v", cerr, ok)
	}
	if j.Status != StatusError || j.Error != "prepared_expired" {
		t.Fatalf("expired row status=%q error=%q, want error/prepared_expired", j.Status, j.Error)
	}
}

// TestInv12UnreadableFailsClosed: with an unreadable heap, Recover treats every
// row as live — running identities are re-derived, all prepared rows are
// Skipped (not replayed, not CAS-expired), so nothing is released and the slot
// stays fenced. (Negative: nothing released. Positive: nothing lost.)
func TestInv12UnreadableFailsClosed(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	base := time.Unix(1_730_000_000, 0)
	clk := NewFakeClock(base.Add(5000 * time.Second)) // well past the window
	q := newRecoverHarness(t, clk, reg)

	running := admitCoding(t, q, "service:run", "model-coding", 3)
	prepared := admitCoding(t, q, "service:prep", "model-coding", 3)

	if _, err := q.store.db.Exec(`UPDATE jobs SET status='running', started_ts=? WHERE job_id=?`,
		float64(base.Unix()), running); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	if _, err := q.store.db.Exec(`UPDATE jobs SET status='prepared', queued_ts=? WHERE job_id=?`,
		float64(base.Unix()), prepared); err != nil {
		t.Fatalf("set prepared: %v", err)
	}

	// Force the dispatch-heap liveness to be unreadable (in-package), so the
	// heap cannot prove any id is live.
	q.heap.unreadable = true

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover with unreadable heap must not error: %v", err)
	}

	// Positive: the running identity is re-derived (nothing lost).
	if len(res.Running) != 1 || res.Running[0].JobID != running {
		t.Fatalf("Running = %+v, want [%s] (running identities re-derived)", res.Running, running)
	}
	// Positive: the prepared row is treated as live (Skipped) — not replayed and
	// not CAS-expired.
	if len(res.Skipped) != 1 || res.Skipped[0].JobID != prepared {
		t.Fatalf("Skipped = %+v, want [%s] (unreadable heap => treat as live)", res.Skipped, prepared)
	}
	if len(res.Prepared) != 0 || len(res.Expired) != 0 {
		t.Fatalf("unreadable heap must release nothing: Prepared=%d Expired=%d (want 0,0)",
			len(res.Prepared), len(res.Expired))
	}

	// Negative: the prepared row must NOT have been CAS-expired (no release).
	j, ok, cerr := q.store.findByID(prepared)
	if cerr != nil || !ok {
		t.Fatalf("Skipped row must persist: find err=%v ok=%v", cerr, ok)
	}
	if j.Status != StatusPrepared {
		t.Fatalf("unreadable-heap prepared row status = %q, want prepared (never CAS-expired)", j.Status)
	}
}
