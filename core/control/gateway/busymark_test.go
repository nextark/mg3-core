package gateway

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
)

// TestEntryFreeSelfHealsOnTerminalJob is the 2026-10-30 busy-mark leak class
// pin: the entry bookkeeping is never authority — only a row the queue
// considers IN-FLIGHT (running/prepared) may occupy an entry. A mark over a
// TERMINAL row (writer-path leak), a QUEUED row older than the ack bound
// (the ack-desync: the queue never learned of the accept — the mark blocked
// its own resync re-offer and froze the whole card-2 lane), or a missing job
// reads free and self-clears. A QUEUED row's mark YOUNGER than the ack bound
// is an accept whose running CAS is still landing and stays busy (2026-11-02).
// Contrast: a live running row keeps its entry busy (the positive case).
func TestEntryFreeSelfHealsOnTerminalJob(t *testing.T) {
	f := newClearFixture(t)

	// (a) positive: a RUNNING job's mark reads busy; terminal frees it.
	jobID, _ := f.runningJob(false)
	f.sl.markEntryBusy("entry-x", jobID)
	if f.sl.EntryFree("entry-x") {
		t.Fatal("a mark over a RUNNING job must read busy (the positive case)")
	}
	if _, err := f.q.Fail(jobID, "test", "terminal for the pin"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	if !f.sl.EntryFree("entry-x") {
		t.Fatal("a mark over a TERMINAL job must read free — the writer-leak class")
	}
	f.sl.entryMu.Lock()
	_, stillBusy := f.sl.busy["entry-x"]
	f.sl.entryMu.Unlock()
	if stillBusy {
		t.Fatal("EntryFree must CLEAR a stale mark, not just answer free around it")
	}

	// (b) a mark whose job is gone (never admitted) is stale too.
	f.sl.markEntryBusy("entry-y", "no-such-job")
	if !f.sl.EntryFree("entry-y") {
		t.Fatal("a mark over a job that does not exist must read free")
	}

	// (c) the ack-desync case: a mark over a row the queue still considers
	// QUEUED is debris that blocked its own re-offer — the card-b-lane freeze
	// (live 2026-10-30: the entry read busy over a queued row while the
	// queue-side gate was provably clear).
	adm := f.q.Admit(queue.AdmitInput{Persona: "chat.t", Payload: []byte(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	f.sl.markEntryBusy("entry-z", adm.Job.JobID)
	if f.sl.EntryFree("entry-z") {
		t.Fatal("a FRESH mark over a QUEUED row is an accept whose running CAS is landing — it must read busy (2026-11-02)")
	}
	f.clk.advance(f.sl.ackTimeout + time.Second)
	if !f.sl.EntryFree("entry-z") {
		t.Fatal("a mark over a QUEUED row older than the ack bound is the ack-desync debris and must read free — it blocks the resync re-offer (INV-execution-1)")
	}
}
