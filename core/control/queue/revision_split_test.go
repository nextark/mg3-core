package queue

// A4 (2026-11-25): a write invalidates only what it
// changed. The store's single revision (gen) was bumped by every write, so a
// write that changed no row the caches hold threw them away anyway (K6):
//   (a) a render progress report bumped it (no cache holds a progress row);
//   (b) a no-op compare-and-swap bumped it (no row changed);
//   (c) any job write bumped it, and the telemetry cache followed the same
//       revision — so every job write threw both cards' telemetry ledgers
//       away, which only a telemetry write or the retention prune changes.
// The revision is now split: the rows and queued-rows caches follow rowsRev
// (bumped only when a job row changed) and the telemetry ledger cache follows
// telemRev (bumped where telemetry rows are written or pruned). Each pin
// below: the revision a cache follows is unchanged after a write that does
// not concern it, and the reader still sees the new data on its next read.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// TestSetRenderProgressBumpsNoRevision (A4a): a progress report changes a
// job_progress row, which no revision-keyed cache holds (grep: the only
// reader is RenderProgressFor, a direct read), so it leaves BOTH revisions
// unchanged. The reader still sees the new data on its next read.
func TestSetRenderProgressBumpsNoRevision(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	st := q.store

	// A render job (its progress row's owner) and its first report.
	render := Job{JobID: "render-pin", Kind: KindRender, Executor: "persona-a", ExternalRef: "pin-1",
		Persona: "persona-a", Priority: 3, Status: StatusQueued, QueuedAt: 1730000001, Chain: []string{"card-x"}}
	if err := st.insert(render, 1730000001); err != nil {
		t.Fatalf("insert render row: %v", err)
	}
	rowsBefore, telemBefore := st.rowsRev.Load(), st.telemRev.Load()
	p := RenderProgress{Phase: RenderPhases[1], Step: 1, Steps: 4, Rate: 2, Unit: RenderRateUnits[0], UpdatedTS: 1730000002}
	if err := q.SetRenderProgress("render-pin", p); err != nil {
		t.Fatalf("SetRenderProgress: %v", err)
	}
	if got := st.rowsRev.Load(); got != rowsBefore {
		t.Fatalf("SetRenderProgress bumped the rows revision %d -> %d, want unchanged (no cache holds a progress row)", rowsBefore, got)
	}
	if got := st.telemRev.Load(); got != telemBefore {
		t.Fatalf("SetRenderProgress bumped the telemetry revision %d -> %d, want unchanged (the ledger is unchanged)", telemBefore, got)
	}
	// The reader still sees the new data on its next read (direct, fresh).
	got, ok, err := q.RenderProgressFor("render-pin")
	if err != nil || !ok || got.Phase != p.Phase || got.Step != p.Step || got.Rate != p.Rate {
		t.Fatalf("RenderProgressFor after the report = %+v ok=%v (%v), want the reported progress", got, ok, err)
	}
}

// TestCasNoOpInvalidatesNoRevision (A4b): a compare-and-swap whose
// precondition did not hold (rowcount 0) changed no row, so it leaves the
// rows revision unchanged — before A4b it was bumped on every write,
// throwing the caches away for a no-op. A successful transition still
// bumps the rows revision, and the reader sees the new state.
func TestCasNoOpInvalidatesNoRevision(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	st := q.store
	adm := q.Admit(AdmitInput{Subject: "service:cas", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	// A transition whose precondition does not hold (the row is queued, not
	// done): rowcount 0, no row changed.
	before := st.rowsRev.Load()
	if _, ok, err := st.cas(adm.Job.JobID,
		`UPDATE jobs SET status='running', started_ts=1730000002, updated_at=1730000002 WHERE job_id=? AND status='done'`,
		adm.Job.JobID); err != nil || ok {
		t.Fatalf("cas no-op = (ok=%v, %v), want not changed and no error (the row is not done)", ok, err)
	}
	if got := st.rowsRev.Load(); got != before {
		t.Fatalf("a 0-row cas bumped the rows revision %d -> %d, want unchanged (no row changed; the cache keeps what it holds)", before, got)
	}
	// A successful transition (queued -> running) DID change a row: the
	// rows revision moves and the reader sees the new state on its next
	// read.
	if _, ok, err := st.cas(adm.Job.JobID,
		`UPDATE jobs SET status='running', started_ts=1730000002, updated_at=1730000002 WHERE job_id=? AND status='queued'`,
		adm.Job.JobID); err != nil || !ok {
		t.Fatalf("cas transition = (ok=%v, %v), want the transition", ok, err)
	}
	if got := st.rowsRev.Load(); got == before {
		t.Fatal("a changed row left the rows revision unchanged; the rows cache would serve the stale state")
	}
	if j, err := q.Get(adm.Job.JobID); err != nil || j.Status != StatusRunning {
		t.Fatalf("the row after the transition = %v (%v), want running", j, err)
	}
}

// TestTelemetryCacheFollowsItsOwnRevision (A4c): the telemetry ledger's
// cache is keyed by the TELEMETRY revision, not the rows revision. A job-row
// write leaves it valid (the ledger is unchanged; no re-scan), and a
// telemetry write invalidates it and the reader sees the new ledger on its
// next read. Before A4c the job write threw both cards' ledgers away.
func TestTelemetryCacheFollowsItsOwnRevision(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	st := q.store
	card := "card-pin"

	// One recorded generation on the card warms the ledger cache.
	if err := st.recordTelemetry("gen-a", &wire.Timings{PromptTokens: 10, GeneratedTokens: 5,
		KVClassAtStart: wire.KVClassCold, Model: "m-p", Card: card}); err != nil {
		t.Fatalf("recordTelemetry: %v", err)
	}
	warm, err := st.telemetryForCard(card)
	if err != nil || len(warm) != 1 {
		t.Fatalf("telemetryForCard = %d rows (%v), want the one record", len(warm), err)
	}
	telemAfterRecord := st.telemRev.Load()
	if telemAfterRecord == 0 {
		t.Fatal("a telemetry write did not bump the telemetry revision")
	}

	// A job-row write (a fresh queued row) does NOT change the ledger.
	adm := q.Admit(AdmitInput{Subject: "service:pin", Persona: "model-coding", Priority: ptrP(3), NativeSession: fixtureIdentity(q, "model-coding")})
	if adm.Error != nil {
		t.Fatalf("admit: %v", adm.Error)
	}
	if got := st.telemRev.Load(); got != telemAfterRecord {
		t.Fatalf("a job-row write bumped the telemetry revision %d -> %d, want unchanged (the ledger is unchanged; the cache stays warm)", telemAfterRecord, got)
	}
	// The cache still serves the ledger after the unrelated job write: the
	// reader gets the SAME backing slice (a cache hit). A cache keyed on
	// the ROWS revision would have re-scanned and returned a fresh slice —
	// the right answer, the cost the fix removes.
	after, err := st.telemetryForCard(card)
	if err != nil || len(after) != 1 {
		t.Fatalf("telemetryForCard after the job write = %d rows (%v), want the warm cache", len(after), err)
	}
	if &warm[0] != &after[0] {
		t.Fatal("a job-row write threw the ledger cache away: the reader re-scanned the ledger (a fresh slice) — the cache follows the rows revision, not the telemetry revision")
	}

	// A second generation is a ledger write: the revision moves and the
	// reader sees the new record on its next read (newest first).
	clk.Advance(10 * time.Second)
	if err := st.recordTelemetry("gen-b", &wire.Timings{PromptTokens: 10, GeneratedTokens: 7,
		KVClassAtStart: wire.KVClassCold, Model: "m-p", Card: card}); err != nil {
		t.Fatalf("recordTelemetry 2: %v", err)
	}
	if got := st.telemRev.Load(); got == telemAfterRecord {
		t.Fatal("a telemetry write left the telemetry revision unchanged; the cache would serve the stale ledger")
	}
	rows, err := st.telemetryForCard(card)
	if err != nil || len(rows) != 2 || rows[0].Timings == nil || rows[0].Timings.GeneratedTokens != 7 {
		t.Fatalf("telemetryForCard after the ledger write = %d rows (%v), want the new newest-first ledger", len(rows), err)
	}
}
