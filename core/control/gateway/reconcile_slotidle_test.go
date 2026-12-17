package gateway

// reconcile_slotidle_test.go pins the slot-idle reconcile's guard ORDER
// (release blocker B2, operator 2026-12-12): the incarnation (epoch) guard
// runs BEFORE the freshness watermark is updated — a report of another
// execution process is never fresh, never recorded, and NEVER lifts
// lastSlotRev. Before the fix the freshness guard ran first and wrote the
// watermark, so an old-epoch report with a high revision POISONED the
// watermark; the live peer's next (lower-revision) report was filtered as
// stale and the departed job's row stayed running forever (the operator's
// repro: old revision 10 caused current revision 2 to be discarded).
//
// In-package on purpose: peerEpoch/lastSlotRev/lastSlot/reconcileSlotIdle
// are unexported (the PARENT DECISION ratified this test home).

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/control/queue"
	"github.com/nextark/mg3-core/core/wire"
)

// TestSlotIdleRejectsAnOldEpochReportWithoutPoisoningTheWatermark is the
// operator's repro, end to end through the real reconcile:
//
//  1. the live peer's epoch is "exec-live"; jobA is running on the entry
//     (AdoptLateAccept + a bound generation row).
//  2. an OLD-epoch report (exec-old, revision 10) names jobA as departed.
//     It must be rejected by the incarnation guard WITHOUT lifting the
//     freshness watermark: jobA stays running AND lastSlotRev[entry] == 0.
//     (On the old code the watermark lifts to 10 before the epoch check
//     rejects the report — the poison.)
//  3. the LIVE peer's report (exec-live, revision 3) names jobA as
//     departed. It is NOT stale and reconciles: jobA terminalizes with the
//     named slot_idle_no_terminal reason. (On the old code revision 3 <=
//     the poisoned watermark 10 and the valid report is discarded — jobA
//     stays running.)
func TestSlotIdleRejectsAnOldEpochReportWithoutPoisoningTheWatermark(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	const entry = "GPU-test"

	// The live peer's epoch: the incarnation guard's reference.
	f.sl.peerEpoch = "exec-live"

	// jobA running on the entry: admit, then AdoptLateAccept (the queued ->
	// running CAS that stamps executed_entry with the entry the report names —
	// the late-accept convergence's own shape), then the bound generation row
	// (runningJob does admit+dispatch+gen; here the row is admitted by hand so
	// the adopt is the running write).
	adm := f.q.Admit(queue.AdmitInput{
		Persona: "chat.t", Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	jobA, genA := adm.Job.JobID, adm.Job.JobID
	if adopted, err := f.q.AdoptLateAccept(jobA, entry); err != nil || !adopted {
		t.Fatalf("AdoptLateAccept = (%v,%v), want adopted", adopted, err)
	}
	now := float64(f.clk.now.Unix())
	if err := f.sl.gen.upsert(Generation{
		GenID: genA, QueueJobID: jobA, Persona: "chat.t",
		State: "admitted", Owner: genA,
		Released: false, CreatedTS: now, UpdatedTS: now,
	}, now); err != nil {
		t.Fatalf("gen upsert: %v", err)
	}
	if j, err := f.q.Get(jobA); err != nil || j.Status != queue.StatusRunning || j.ExecutedEntry != entry {
		t.Fatalf("jobA = (%+v,%v), want running on %s", j, err, entry)
	}

	// The deterministic terminal observation (nil in production).
	terms := make(chan string, 4)
	f.sl.SetSlotIdleSinkForTest(func(jobID, _ string) { terms <- jobID })

	// (2) The old-epoch report: rejected by the incarnation guard, and it must
	// NOT poison the freshness watermark.
	f.sl.reconcileSlotIdle(wire.SlotState{
		Entry: entry, Phase: "idle", Epoch: "exec-old", Revision: 10,
		DepartedJobID: jobA, At: float64(f.clk.now.Unix())})
	if j, err := f.q.Get(jobA); err != nil || j.Status != queue.StatusRunning {
		t.Fatalf("an old-epoch report terminalized the live row: (%+v,%v), want running", j, err)
	}
	f.sl.slotIdleMu.Lock()
	poisoned := f.sl.lastSlotRev[entry]
	f.sl.slotIdleMu.Unlock()
	if poisoned != 0 {
		t.Fatalf("the rejected old-epoch report lifted the freshness watermark to %d, want 0 (a rejected report must never poison it)", poisoned)
	}

	// (3) The live peer's report: NOT stale (the watermark was never poisoned)
	// and it reconciles — jobA terminalizes with the named reason.
	f.sl.reconcileSlotIdle(wire.SlotState{
		Entry: entry, Phase: "idle", Epoch: "exec-live", Revision: 3,
		DepartedJobID: jobA, At: float64(f.clk.now.Unix())})
	deadline := time.After(3 * time.Second)
	for len(terms) == 0 {
		select {
		case <-deadline:
			t.Fatal("the live-epoch report never reconciled the departed job (the poisoned watermark filtered it)")
		case got := <-terms:
			if got != jobA {
				t.Fatalf("terminalized job = %q, want %q", got, jobA)
			}
		}
	}
	j, err := f.q.Get(jobA)
	if err != nil || j.Status != queue.StatusError ||
		j.Error != slotIdleCode+":"+fmt.Sprintf(slotIdleMsg, entry) {
		t.Fatalf("jobA = (%+v,%v), want error %s (the valid live-epoch report is never discarded)", j, err, slotIdleCode)
	}
	if g, ok := f.sl.GenerationState(genA); !ok || !g.Terminal {
		t.Errorf("generation = (%+v,%v), want terminal with the row", g, ok)
	}
	f.sl.slotIdleMu.Lock()
	rev := f.sl.lastSlotRev[entry]
	f.sl.slotIdleMu.Unlock()
	if rev != 3 {
		t.Fatalf("lastSlotRev[entry] = %d, want 3 (the passing report lifts the watermark)", rev)
	}
}
