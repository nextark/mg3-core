package queue

// Finished-state retention (the OOM evidence): before this policy the queue
// store retained every request payload and result body forever, and the rows
// cache (store.listAllCached) pinned one full-table snapshot — including the
// vision QC clients' base64 image payloads — in RAM. That is the 25-43GB
// growth that OOMed the host. The reference bounds this with its finished
// state keep-trim (queue/_persistence.py: keep = max(100, 1000) newest
// finished rows) and its terminal payload deletion (queue/_retention.py
// delete_terminal_payload: a proven-terminal row's request payload is
// deleted; active rows are never touched).
//
// These tests pin the retention behavior at its owner: after N jobs with
// large payloads run to terminal, terminal rows retain NO payload, the
// retained heavy bytes are bounded, the rows cache observes the same bound,
// and finished rows are capped at retainFinishedRows with active rows
// untouched.

import (
	"bytes"
	"runtime"
	"testing"
	"time"
)

// retainedHeavyBytes sums the payload+result bytes the store retains across
// every row — the exact bytes the rows cache pins in RAM.
func retainedHeavyBytes(rows []Job) int {
	total := 0
	for _, j := range rows {
		total += len(j.Payload) + len(j.Result)
	}
	return total
}

func TestTerminalRetentionEvictsPayloads(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	var base runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&base)

	payload := bytes.Repeat([]byte("A"), 256<<10) // the QC-class request body
	const n = 32
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		v := 3
		r := q.Admit(AdmitInput{Persona: "model-chat", Priority: &v, Payload: payload})
		if r.Error != nil {
			t.Fatalf("admit %d: %v", i, r.Error)
		}
		ids = append(ids, r.Job.JobID)
	}
	// The dispatch hot scan reads the full table; with payloads live that is
	// the churn the estimator's call graph walks.
	if rows := q.Ordered(); len(rows) != n {
		t.Fatalf("Ordered() = %d rows, want %d", len(rows), n)
	}
	for i, id := range ids {
		clk.Advance(time.Second)
		if _, err := q.Complete(id, map[string]any{"ok": true}); err != nil {
			t.Fatalf("complete %d: %v", i, err)
		}
	}

	rows, err := q.store.listAll()
	if err != nil {
		t.Fatalf("listAll: %v", err)
	}
	for _, j := range rows {
		if j.Status.terminal() && len(j.Payload) != 0 {
			t.Errorf("terminal row %s retains %d payload bytes (the reference deletes request payloads at terminal)", j.JobID, len(j.Payload))
		}
	}
	if heavy := retainedHeavyBytes(rows); heavy >= 1<<20 {
		t.Errorf("retained heavy bytes = %d, want < 1MiB for %d bytes of admitted payloads", heavy, n*len(payload))
	}

	// The rows cache is the RAM pin: it must observe the same eviction.
	cached, err := q.store.listAllCached()
	if err != nil {
		t.Fatalf("listAllCached: %v", err)
	}
	if heavy := retainedHeavyBytes(cached); heavy >= 1<<20 {
		t.Errorf("cached heavy bytes = %d, want < 1MiB (the cache pins these in RAM)", heavy)
	}

	// Heap corroboration: with terminal payloads evicted, the live heap must
	// not grow by the admitted payload volume (8 MiB here).
	var after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > base.HeapAlloc+4<<20 {
		t.Errorf("heap grew %d bytes after admitting %d bytes of payloads — terminal payloads are retained",
			after.HeapAlloc-base.HeapAlloc, n*len(payload))
	}
}

func TestFinishedRetentionCapsRows(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	// One job that stays active across the whole churn: active rows are
	// outside the retention predicates and must never be trimmed.
	v := 3
	kept := q.Admit(AdmitInput{Persona: "model-chat", Priority: &v, Payload: []byte("live")})
	if kept.Error != nil {
		t.Fatalf("admit active: %v", kept.Error)
	}
	activeID := kept.Job.JobID

	total := retainFinishedRows + 5
	for i := 0; i < total; i++ {
		clk.Advance(time.Second) // distinct finish times: exactly the newest N survive
		id := admitQueued(t, q, "s", "model-chat", 3)
		if _, err := q.Complete(id, map[string]any{"i": i}); err != nil {
			t.Fatalf("complete %d: %v", i, err)
		}
	}

	rows, err := q.store.listAll()
	if err != nil {
		t.Fatalf("listAll: %v", err)
	}
	finished, active := 0, 0
	activeKept := false
	for _, j := range rows {
		switch j.Status {
		case StatusDone, StatusError, StatusCancelled:
			finished++
		default:
			active++
			if j.JobID == activeID {
				activeKept = true
			}
		}
	}
	if finished != retainFinishedRows {
		t.Errorf("finished rows retained = %d, want exactly %d (the reference's DEFAULT_QUEUE_STATE_RETAIN_FINISHED)", finished, retainFinishedRows)
	}
	if !activeKept || active != 1 {
		t.Errorf("active rows = %d (kept=%v), want the one live row untouched", active, activeKept)
	}
}
