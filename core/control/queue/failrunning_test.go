package queue

// FailRunning — the attempt-scoped terminalize (review 2026-12-11 blocker
// 2, CORE_REQUESTS 2026-12-11 L322). The slot-idle reconcile must terminalize
// the ONE attempt that departed, never the entry's whole current set. Fail's CAS
// accepts queued/running/prepared (`readyStates`), so an entry-only idle report
// could terminalize a job a later accept had just started. FailRunning's CAS is
// scoped `status='running' AND executed_entry=?`: a queued, prepared, terminal or
// other-entry row is left untouched (ErrStateMismatch — the caller keeps its mark
// for a retryable reconcile).
//
// These tests pin the scope at the queue's authoritative boundary: a running row
// on the named entry terminalizes exactly once; a queued row, a running row on
// ANOTHER entry, and an already-terminal row are each left untouched.

import (
	"errors"
	"testing"
	"time"
)

// TestFailRunningTerminalizesOnlyAStillRunningRowOnTheNamedEntry is the scope's
// core: the one still-running row on the named entry terminalizes (exactly once),
// while a queued row, a running row on another entry, and an already-terminal row
// are each left untouched (ErrStateMismatch).
func TestFailRunningTerminalizesOnlyAStillRunningRowOnTheNamedEntry(t *testing.T) {
	t.Parallel()
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "failrunning"), Options{Clock: NewFakeClock(time.Unix(1_730_000_000, 0))})

	// A running row on entry "entry-A" (the accept's executed_entry).
	running := admitQueued(t, q, "svc:fr-run", "model-coding", 3)
	if _, err := q.markRunning(running, "entry-A"); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	// A QUEUED row (never accepted).
	queued := admitQueued(t, q, "svc:fr-queued", "model-coding", 3)
	// A running row on ANOTHER entry.
	otherEntry := admitQueued(t, q, "svc:fr-other", "model-coding", 3)
	if _, err := q.markRunning(otherEntry, "entry-B"); err != nil {
		t.Fatalf("markRunning: %v", err)
	}

	// The departed attempt: the running row on entry-A terminalizes.
	j, err := q.FailRunning(running, "entry-A", "slot_idle_no_terminal", "departed")
	if err != nil {
		t.Fatalf("FailRunning(running, entry-A): %v", err)
	}
	if j.Status != StatusError {
		t.Fatalf("running row status = %v, want error", j.Status)
	}

	// The QUEUED row is untouched (Fail would have accepted it via readyStates).
	jq, err := q.Get(queued)
	if err != nil {
		t.Fatalf("Get(queued): %v", err)
	}
	if jq.Status != StatusQueued {
		t.Fatalf("queued row status = %v, want queued (FailRunning never terminalizes a queued row)", jq.Status)
	}
	if _, err := q.FailRunning(queued, "entry-A", "slot_idle_no_terminal", "departed"); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("FailRunning(queued) = %v, want ErrStateMismatch", err)
	}

	// The running row on ANOTHER entry is untouched.
	jo, err := q.Get(otherEntry)
	if err != nil {
		t.Fatalf("Get(otherEntry): %v", err)
	}
	if jo.Status != StatusRunning {
		t.Fatalf("other-entry row status = %v, want running (FailRunning is entry-scoped)", jo.Status)
	}
	if _, err := q.FailRunning(otherEntry, "entry-A", "slot_idle_no_terminal", "departed"); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("FailRunning(otherEntry, entry-A) = %v, want ErrStateMismatch (scoped by entry)", err)
	}

	// An already-terminal row is untouched (exactly-once).
	if _, err := q.FailRunning(running, "entry-A", "slot_idle_no_terminal", "departed"); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("FailRunning(already-terminal) = %v, want ErrStateMismatch (exactly once)", err)
	}
}

// TestFailRunningCarriesTheNamedReason verifies the terminal error carries the
// reason the CAS wrote (the named slot_idle_no_terminal terminal).
func TestFailRunningCarriesTheNamedReason(t *testing.T) {
	t.Parallel()
	q := newFromStore(fixtureRegistry(t), newTempStore(t, "failrunning-reason"), Options{Clock: NewFakeClock(time.Unix(1_730_000_000, 0))})
	jobID := admitQueued(t, q, "svc:fr-reason", "model-coding", 3)
	if _, err := q.markRunning(jobID, "entry-A"); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	j, err := q.FailRunning(jobID, "entry-A", "slot_idle_no_terminal", "entry entry-A reported idle with no running job")
	if err != nil {
		t.Fatalf("FailRunning: %v", err)
	}
	want := "slot_idle_no_terminal:entry entry-A reported idle with no running job"
	if j.Error != want {
		t.Fatalf("row error = %q, want %q", j.Error, want)
	}
}
