package queue

// INV-queue-9 internal: recovery is strict. Reopen the store and re-derive state
// from the persisted rows: a missing or corrupt queued row fails loud (a named
// ConfigError-style error, never a silent skip); execution identity (the jobs
// that were running when the process died) is re-derived; and the payload is
// de-duplicated against the live heap before replay. This exercises
// store.Recover + validateRow + liveHeap, not reachable from the external
// test package (the heap and the strict boundary are unexported).

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// newRecoverHarness builds a Queue with the default starvation bound for the
// recovery tests. The live heap (q.heap) is the dedup target.
func newRecoverHarness(t *testing.T, clk Clock, reg *config.Registry) *Queue {
	t.Helper()
	store := newTempStore(t, "harnessrec")
	q := newFromStore(reg, store, Options{Clock: clk})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// TestInv9RunningIsRederived: a row persisted as running is re-derived as a
// running execution identity by Recover (execution identity survives reopen).
func TestInv9RunningIsRederived(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	// Simulate a process death mid-execution: the row is running.
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET status='running', started_ts=? WHERE job_id=?`,
		float64(clk.Now().Unix()), id); err != nil {
		t.Fatalf("mark running: %v", err)
	}

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(res.Running) != 1 || res.Running[0].JobID != id {
		t.Fatalf("running re-derivation = %+v (want 1 running job %s)", res.Running, id)
	}
	if len(res.Prepared)+len(res.Expired)+len(res.Skipped) != 0 {
		t.Fatalf("unexpected recovery buckets: %+v", res)
	}
}

// TestInv9PreparedWithinWindowIsReplayed: a prepared job within the prepared
// lease window is re-derived into the Prepared bucket (ready to re-release).
func TestInv9PreparedWithinWindowIsReplayed(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	base := time.Unix(1_730_000_000, 0)
	clk := NewFakeClock(base.Add(10 * time.Minute)) // 10 min later
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	// Park the job in prepared before the process died (prepared rows have no
	// payload requirement, unlike queued rows).
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET status='prepared', queued_ts=? WHERE job_id=?`,
		float64(base.Unix()), id); err != nil {
		t.Fatalf("set prepared + queued_ts: %v", err)
	}

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(res.Prepared) != 1 || res.Prepared[0].JobID != id {
		t.Fatalf("prepared re-release = %+v (want %s)", res.Prepared, id)
	}
	if len(res.Expired) != 0 {
		t.Fatalf("prepared within window must not expire: %+v", res.Expired)
	}
}

// TestInv9PreparedPastWindowIsCASExpired: a prepared job past the prepared
// lease window is CAS-swapped to a marked terminal error (never deleted).
func TestInv9PreparedPastWindowIsCASExpired(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	base := time.Unix(1_730_000_000, 0)
	clk := NewFakeClock(base.Add(1801 * time.Second)) // past the window
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET status='prepared', queued_ts=? WHERE job_id=?`,
		float64(base.Unix()), id); err != nil {
		t.Fatalf("set prepared + queued_ts: %v", err)
	}

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(res.Expired) != 1 || res.Expired[0].JobID != id {
		t.Fatalf("expired = %+v (want %s)", res.Expired, id)
	}
	// The row must still exist (never deleted), marked as a terminal error.
	j, ok, err := q.store.findByID(id)
	if err != nil || !ok {
		t.Fatalf("expired row must persist: find err=%v ok=%v", err, ok)
	}
	if j.Status != StatusError || j.Error != "prepared_expired" {
		t.Fatalf("expired row status=%q error=%q, want error/prepared_expired", j.Status, j.Error)
	}
}

// TestInv9PreparedInLiveHeapIsSkippedDedup: a prepared job whose id is already
// live in the heap is de-duplicated (Skipped), not replayed.
func TestInv9PreparedInLiveHeapIsSkippedDedup(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	q.heap.add(id) // the process already holds this job live
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET status='prepared' WHERE job_id=?`, id); err != nil {
		t.Fatalf("set prepared: %v", err)
	}

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].JobID != id {
		t.Fatalf("dedup skip = %+v (want %s)", res.Skipped, id)
	}
	if len(res.Prepared) != 0 {
		t.Fatalf("a live job must not be replayed: %+v", res.Prepared)
	}
}

// TestInv9MissingPayloadFailsLoud: a queued row with a missing payload is a
// durable failure; Recover returns a named error, never a silent skip.
func TestInv9MissingPayloadFailsLoud(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET payload=NULL WHERE job_id=?`, id); err != nil {
		t.Fatalf("null payload: %v", err)
	}

	_, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err == nil {
		t.Fatal("Recover with empty queued payload must fail loud")
	}
	if got := err.Error(); !strings.Contains(got, "payload") {
		t.Errorf("expected a payload corruption error, got %q", got)
	}
}

// TestInv9QueuedRenderRowWithoutPayloadRecovers: a render row carries no
// payload by design (QUEUE_PLAN Packet C); boot recovery must not call it
// corrupt (2026-11-25 19:07: 63 queued render rows kept mg3-control from booting).
func TestInv9QueuedRenderRowWithoutPayloadRecovers(t *testing.T) {
	t.Parallel()
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET payload=NULL, kind='render' WHERE job_id=?`, id); err != nil {
		t.Fatalf("render row: %v", err)
	}
	if _, err := q.store.Recover(q.heap, clk.Now(), preparedWindow); err != nil {
		t.Fatalf("Recover refused a queued render row without payload: %v", err)
	}
}

// TestInv9UnknownStatusFailsLoud: a row carrying an out-of-enum status is
// corruption and fails loud.
func TestInv9UnknownStatusFailsLoud(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET status='frobnicated' WHERE job_id=?`, id); err != nil {
		t.Fatalf("corrupt status: %v", err)
	}

	_, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err == nil {
		t.Fatal("Recover with unknown status must fail loud")
	}
	if got := err.Error(); !strings.Contains(got, "status") {
		t.Errorf("expected a status corruption error, got %q", got)
	}
}

// TestInv9EmptyJobIDFailsLoud: a row with an empty job_id is corruption and
// fails loud.
func TestInv9EmptyJobIDFailsLoud(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET job_id='' WHERE job_id=?`, id); err != nil {
		t.Fatalf("empty job_id: %v", err)
	}

	_, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err == nil {
		t.Fatal("Recover with empty job_id must fail loud")
	}
	if got := err.Error(); !strings.Contains(got, "job_id") {
		t.Errorf("expected a job_id corruption error, got %q", got)
	}
}

// TestInv9PriorityOutOfRangeFailsLoud: a row with a priority outside 1-5 is
// corruption and fails loud.
func TestInv9PriorityOutOfRangeFailsLoud(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	id := admitQueued(t, q, "service:persona-m", "model-coding", 3)
	if _, err := q.store.db.Exec(
		`UPDATE jobs SET priority=9 WHERE job_id=?`, id); err != nil {
		t.Fatalf("corrupt priority: %v", err)
	}

	_, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err == nil {
		t.Fatal("Recover with out-of-range priority must fail loud")
	}
	if got := err.Error(); !strings.Contains(got, "priority") {
		t.Errorf("expected a priority corruption error, got %q", got)
	}
}

// TestInv9MixedValidAndCorruptFailsOnCorrupt: a store holding one good row plus
// one corrupt row fails on the corrupt row; the good row is never silently
// replayed.
func TestInv9MixedValidAndCorruptFailsOnCorrupt(t *testing.T) {
	reg := loadRegistryWithBandWaits(t, defaultBandWaits)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newRecoverHarness(t, clk, reg)

	good := admitQueued(t, q, "service:persona-m", "model-coding", 2)
	bad := admitQueued(t, q, "service:persona-m", "model-coding", 4)
	if _, err := q.store.db.Exec(`UPDATE jobs SET status='nope' WHERE job_id=?`, bad); err != nil {
		t.Fatalf("corrupt bad row: %v", err)
	}

	res, err := q.store.Recover(q.heap, clk.Now(), preparedWindow)
	if err == nil {
		t.Fatalf("Recover with a corrupt row must fail loud, got res=%+v", res)
	}
	// The good job must not have been replayed: it is nowhere in the result.
	for _, j := range res.Prepared {
		if j.JobID == good {
			t.Fatalf("good job %s was replayed despite corruption: %+v", good, res)
		}
	}
}
