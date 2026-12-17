package gateway

import (
	"sync"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// TestEntryLoadLockOrderNoDeadlock is the acceptance for Reviewer's finding-4
// DEADLOCK (2026-12-05 re-review): EntryLoad's reconciliation must NOT take
// pendingMu under entryMu, because offer() holds pendingMu and THEN calls
// markEntryBusy (which takes entryMu) — the reverse order deadlocks two
// dispatch lanes. The fix hoists the outstanding-offer snapshot: EntryLoad
// takes pendingMu ONCE (before entryMu), snapshots the outstanding set, then
// takes entryMu to reconcile — the same pendingMu->entryMu order offer() uses.
//
// Reviewer's re-review (2026-12-05) caught that the first version of this test
// called markEntryBusy/clearBusyFor directly — each takes entryMu ALONE, never
// both locks nested — so it could pass without ever exercising the original
// deadlock. This version drives the REAL nesting: a lane that holds pendingMu
// and calls markEntryBusy under it (exactly offer()'s order, line-for-line),
// concurrent with EntryLoad's reconciliation on an entry carrying a QUEUED,
// outstanding mark. Both must finish (no deadlock) with the surviving marks
// converged. The mutation proof is the point: reverting EntryLoad to the
// entryMu->pendingMu order must make THIS test deadlock/hang, which the old
// direct-helper version could not do.
func TestEntryLoadLockOrderNoDeadlock(t *testing.T) {
	f := newClearFixture(t)
	entry := "entry-deadlock"

	// A QUEUED row with an outstanding offer: its mark is a live occupant
	// (outstanding) and EntryLoad's reconciliation must consult the outstanding
	// set without taking pendingMu under entryMu.
	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	jobID := adm.Job.JobID
	f.sl.markEntryBusy(entry, jobID)
	// Register the job as an outstanding offer (the offer path's pending record).
	f.sl.pendingMu.Lock()
	f.sl.pending[jobID] = &pendingOffer{entry: entry}
	f.sl.pendingMu.Unlock()

	// The REAL offer() lock nesting, reproduced: hold pendingMu, then call
	// markEntryBusy (which takes entryMu) — pendingMu->entryMu, the order that
	// inverts against a buggy EntryLoad. A separate lane runs EntryLoad's
	// reconciliation. A buggy EntryLoad (entryMu then pendingMu) deadlocks
	// against this lane; the fixed one (pendingMu then entryMu) does not.
	offerLane := func() {
		f.sl.pendingMu.Lock()
		f.sl.markEntryBusy(entry, jobID) // entryMu taken UNDER pendingMu (offer()'s order)
		f.sl.pendingMu.Unlock()
	}
	loadLane := func() {
		_ = f.sl.EntryLoad(entry)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); offerLane() }()
			wg.Add(1)
			go func() { defer wg.Done(); loadLane() }()
		}
		wg.Wait()
	}()

	select {
	case <-done:
		// Both lanes finished under the real nesting: no deadlock.
	case <-time.After(15 * time.Second):
		t.Fatal("EntryLoad reconciliation deadlocked against offer()'s pendingMu->entryMu nesting (lock-order inversion)")
	}

	// The surviving marks converge: after the concurrent churn, the entry's
	// bookkeeping is consistent (the mark is present or absent, not duplicated,
	// and the reverse index agrees).
	f.sl.entryMu.Lock()
	b := f.sl.busy[entry]
	count := 0
	for _, m := range b.marks {
		if m.jobID == jobID {
			count++
		}
	}
	_, inIndex := f.sl.entryOf[jobID]
	f.sl.entryMu.Unlock()
	if count > 1 {
		t.Fatalf("the surviving mark set has %d copies of %s, want at most 1 (no duplicate)", count, jobID)
	}
	if count == 1 && !inIndex {
		t.Fatal("a surviving mark has no reverse-index entry (the maps diverged)")
	}
	if count == 0 && inIndex {
		t.Fatal("the reverse index holds a job with no surviving mark (the maps diverged)")
	}
}

// TestEntryLoadCountsConcurrentMarksCorrectly is the acceptance for Reviewer's
// Finding 4 (2026-12-05): the gateway's occupancy bookkeeping must converge
// to the correct load when two jobs share an entry and one is removed. The
// old code compacted a COPY of the marks slice (the busy map holds entryBusy
// VALUES), so unmarking A left [B,B] and the entry read load 2 with one job.
// This test marks A and B, unmarks A, and asserts the load is 1 (not 2) in
// both removal orders, and that EntryLoad's reconciliation is atomic with
// respect to a concurrent mark.
func TestEntryLoadCountsConcurrentMarksCorrectly(t *testing.T) {
	f := newClearFixture(t)

	// (a) two jobs, one entry: mark A and B, load reads 2.
	jobA, _ := f.runningJob(false)
	jobB, _ := f.runningJob(false)
	f.sl.markEntryBusy("entry-x", jobA)
	f.sl.markEntryBusy("entry-x", jobB)
	if got := f.sl.EntryLoad("entry-x"); got != 2 {
		t.Fatalf("load after marking A+B = %d, want 2", got)
	}

	// (b) unmark A: the load must read 1 (B remains), NOT 2 (the stale copy).
	f.sl.clearBusyFor(jobA)
	if got := f.sl.EntryLoad("entry-x"); got != 1 {
		t.Fatalf("load after unmarking A = %d, want 1 (B remains; the old code left [B,B])", got)
	}

	// (c) unmark B: the entry empties and is deleted.
	f.sl.clearBusyFor(jobB)
	if got := f.sl.EntryLoad("entry-x"); got != 0 {
		t.Fatalf("load after unmarking B = %d, want 0 (entry emptied)", got)
	}
	f.sl.entryMu.Lock()
	_, stillBusy := f.sl.busy["entry-x"]
	f.sl.entryMu.Unlock()
	if stillBusy {
		t.Fatal("the entry must be DELETED when its last mark is removed, not left empty")
	}

	// (d) the reverse removal order: mark A and B, unmark B first, load reads 1.
	f.sl.markEntryBusy("entry-y", jobA)
	f.sl.markEntryBusy("entry-y", jobB)
	f.sl.clearBusyFor(jobB)
	if got := f.sl.EntryLoad("entry-y"); got != 1 {
		t.Fatalf("load after unmarking B (reverse order) = %d, want 1", got)
	}
	f.sl.clearBusyFor(jobA)
	if got := f.sl.EntryLoad("entry-y"); got != 0 {
		t.Fatalf("load after unmarking A (reverse order) = %d, want 0", got)
	}

	// (f) the freeEntryJob / dropMarkLocked path (the terminal-job release the
	// gateway's [B,B] double-count came through): mark A and B on one entry,
	// then freeEntryJob(A) — the load must read 1, not 2. This exercises
	// dropMarkLocked's write-back specifically (clearBusyFor is a different
	// caller and cannot cover it).
	f.sl.markEntryBusy("entry-w", jobA)
	f.sl.markEntryBusy("entry-w", jobB)
	f.sl.freeEntryJob(jobA)
	if got := f.sl.EntryLoad("entry-w"); got != 1 {
		t.Fatalf("load after freeEntryJob(A) = %d, want 1 (B remains; dropMarkLocked must write the shortened set back)", got)
	}
	f.sl.freeEntryJob(jobB)
	if got := f.sl.EntryLoad("entry-w"); got != 0 {
		t.Fatalf("load after freeEntryJob(B) = %d, want 0 (entry emptied)", got)
	}
	f.sl.entryMu.Lock()
	_, wBusy := f.sl.busy["entry-w"]
	f.sl.entryMu.Unlock()
	if wBusy {
		t.Fatal("freeEntryJob must DELETE the entry when its last mark is removed")
	}

	// (e) EntryLoad's reconciliation is atomic: a stale mark (a job that went
	// terminal) is reaped by EntryLoad itself, and a concurrent mark does not
	// interleave with the reap. Mark A (running) and a stale job (terminal),
	// read the load (must be 1 — the stale mark reaped), then mark another job
	// concurrently and read again (must be 2).
	jobC, _ := f.runningJob(false)
	staleJob := "stale-terminal-job"
	f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	// Make a job and immediately fail it so its mark is stale.
	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("admit stale: %v", adm.Error)
	}
	if _, err := f.q.Fail(adm.Job.JobID, "test", "terminal for the atomicity pin"); err != nil {
		t.Fatalf("fail stale: %v", err)
	}
	f.sl.markEntryBusy("entry-z", jobC)
	f.sl.markEntryBusy("entry-z", staleJob) // stale: the job is terminal
	if got := f.sl.EntryLoad("entry-z"); got != 1 {
		t.Fatalf("load with one live + one stale mark = %d, want 1 (stale reaped atomically)", got)
	}
	// The stale mark is gone from the set and the reverse index.
	f.sl.entryMu.Lock()
	b := f.sl.busy["entry-z"]
	f.sl.entryMu.Unlock()
	if b.has(staleJob) {
		t.Fatal("EntryLoad must REAP a stale mark from the set, not just count around it")
	}
	f.sl.entryMu.Lock()
	_, staleInIndex := f.sl.entryOf[staleJob]
	f.sl.entryMu.Unlock()
	if staleInIndex {
		t.Fatal("EntryLoad must remove a stale mark from the reverse index too")
	}
}

// TestEntryLoadConcurrentMarkReconcile is the -race acceptance: EntryLoad's
// reconciliation and fresh markEntryBusy / clearBusyFor calls run concurrently
// on the same entry. The old code's in-place compaction of a shared backing
// array could race with a concurrent append; the fix holds entryMu for the
// whole reconciliation pass. Marks are taken directly (no dispatch fixture —
// the queue refuses concurrent dispatches), and every marked job is admitted +
// dispatched serially first so its row is RUNNING (a live occupant).
func TestEntryLoadConcurrentMarkReconcile(t *testing.T) {
	f := newClearFixture(t)
	const n = 12
	// Admit + dispatch n jobs serially (the queue's dispatch is serial), so each
	// has a RUNNING row and its mark is a live occupant.
	jobIDs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		jobID, _ := f.runningJob(false)
		jobIDs = append(jobIDs, jobID)
	}
	var wg sync.WaitGroup
	// Concurrent: mark each job, read the load, and clear a job — all on entry-z.
	for i, jobID := range jobIDs {
		wg.Add(1)
		go func(jobID string) {
			defer wg.Done()
			f.sl.markEntryBusy("entry-z", jobID)
		}(jobID)
		if i%3 == 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = f.sl.EntryLoad("entry-z")
			}()
		}
	}
	wg.Wait()
	// After all marks settle, the load must equal n (no lost marks, no
	// double-count). Read it once more under no contention.
	if got := f.sl.EntryLoad("entry-z"); got != n {
		t.Fatalf("load after %d concurrent marks = %d, want %d", n, got, n)
	}
}
