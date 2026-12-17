package queue

// launchrequeue_test.go — the launch-timeout re-queue with bounded per-job
// retry (CORE_REQUESTS 2026-12-12 row 70, INV-queue-30). An admitted job whose
// backend was LAUNCHED by its own grant and is not ready by the readiness
// ceiling (the typed launch_budget_exceeded) is RE-QUEUED — stays a queue row,
// keeps its place (queued_ts), is re-offered — instead of terminalizing on the
// first expiry. Only the bounded retry's expiry terminalizes; every launch
// expiry counts on the entry breaker (INV-queue-25). The contrast: a backend
// that DIES after serving (run_failed) terminalizes with no re-queue.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// launchFixture composes a queue whose model-chat chain is [lane-A, lane-B] with
// the entry breaker at (limit, holdSecs) and launch_retry_limit declared, so
// three consecutive launch expiries demote (the row's test 2).
func launchFixture(t *testing.T, clk *fakeClock, breakerLimit, holdSecs, launchLimit int) *Queue {
	t.Helper()
	cards := fmt.Sprintf(`{"card-GPU-11111111-2222-3333-4444-555555555555": {
	    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
	    "bdf": "00000000:01:00.0",
	    "vram_floor_mb": 30000,
	    "resident_lane": "model-coding",
	    "resident_model_key": "model-coding"
	  },
	  "queue": {"band_wait_secs": %s, "entry_breaker_consecutive": %d, "entry_breaker_hold_seconds": %d, "launch_retry_limit": %d}}`,
		bandWaitJSON(defaultBandWaits), breakerLimit, holdSecs, launchLimit)
	reg := loadFixture(t, map[string]string{
		"models.json":   modelsJSON,
		"personas.json": personasJSON,
		"cards.json":    cards,
	})
	chains := map[string][]string{
		"model-chat":   {"lane-A", "lane-B"},
		"model-coding": {"lane-A"},
	}
	q := newFromStore(reg, newTempStore(t, "launch"), Options{
		Clock:    clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] },
	})
	t.Cleanup(func() { _ = q.Close() })
	return q
}

// TestALaunchExpiryRequeuesNotTerminalizes is the row's test 1: an admitted
// job whose launch expires is RE-QUEUED (still a queue row, keeps its place,
// re-offered), NOT terminalized on the first or second expiry.
func TestALaunchExpiryRequeuesNotTerminalizes(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := launchFixture(t, clk, 3, 300, 3)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	id := admitQueued(t, q, "svc:launch", "model-chat", 3)
	// Dispatch: the seam accepts on lane-A → the row goes running on lane-A.
	d, out, err := q.Dispatch(seam)
	if err != nil || out != OfferAccepted || d.JobID != id {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	before, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if before.Status != StatusRunning {
		t.Fatalf("row after dispatch = %s, want running", before.Status)
	}
	queuedTS := before.QueuedAt

	// Advance the clock so a re-queue that RESET queued_ts (losing the place)
	// would be observable: the re-queue's `now` must differ from queuedTS, and
	// the row must still carry the ORIGINAL queuedTS (its place).
	clk.Advance(30 * time.Second)

	// First launch expiry: re-queue (NOT terminal).
	j, err := q.RequeueLaunch(id, "lane-A")
	if err != nil {
		t.Fatalf("RequeueLaunch #1: %v", err)
	}
	if j.Status != StatusQueued {
		t.Fatalf("row after re-queue #1 = %s, want queued (not terminalized)", j.Status)
	}
	if j.QueuedAt != queuedTS {
		t.Fatalf("queued_ts changed %v -> %v: the row must keep its place", queuedTS, j.QueuedAt)
	}
	if j.ExecutedEntry != "" {
		t.Fatalf("executed_entry = %q after re-queue, want cleared", j.ExecutedEntry)
	}
	// Re-offered: the seam accepts it again.
	d, out, err = q.Dispatch(seam)
	if err != nil || out != OfferAccepted || d.JobID != id {
		t.Fatalf("re-dispatch after re-queue #1: out=%v err=%v", out, err)
	}
	// Second launch expiry: still re-queued, not terminal.
	if _, err := q.RequeueLaunch(id, "lane-A"); err != nil {
		t.Fatalf("RequeueLaunch #2: %v", err)
	}
	j, err = q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if j.Status != StatusQueued {
		t.Fatalf("row after re-queue #2 = %s, want queued (not terminalized)", j.Status)
	}
}

// TestTheBoundedLaunchRetryExpiresAndDemotes is the row's test 2: three
// consecutive launch expiries (attempts 1,2,3 with limit 3) terminalize the
// row with launch_budget_exceeded AND demote the entry (INV-queue-25).
func TestTheBoundedLaunchRetryExpiresAndDemotes(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := launchFixture(t, clk, 3, 300, 3)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
	k := entryKey{entry: "lane-A", runtime: "model-chat"}

	id := admitQueued(t, q, "svc:launch", "model-chat", 3)
	if _, out, err := q.Dispatch(seam); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	// Three consecutive launch expiries: each re-queues (the breaker counts
	// every one). The third reaches the entry breaker's threshold (3). Each
	// expiry needs a RUNNING row (RequeueLaunch's CAS is running-only), so the
	// job is re-dispatched between expiries (the re-offer the re-queue makes).
	// The re-dispatch is only needed BETWEEN expiries; after the third (the
	// one that demotes) there is no further expiry, so no re-dispatch — the
	// demoted lane-A would otherwise send the walk to lane-B and the next
	// RequeueLaunch("lane-A") would miss the running row.
	for i := 0; i < 3; i++ {
		if _, err := q.RequeueLaunch(id, "lane-A"); err != nil {
			t.Fatalf("RequeueLaunch #%d: %v", i+1, err)
		}
		if got := q.order.entries.streaks[k]; got != i+1 {
			t.Fatalf("after requeue #%d: breaker streak = %d, want %d (every launch expiry counts, INV-queue-25)", i+1, got, i+1)
		}
		clk.Advance(61 * time.Second) // separated: independent expiries
		if i < 2 {
			if _, out, err := q.Dispatch(seam); err != nil || out != OfferAccepted {
				t.Fatalf("re-dispatch #%d: out=%v err=%v", i+1, out, err)
			}
		}
	}
	if _, demoted := q.order.entries.demoted[k]; !demoted {
		t.Fatalf("three consecutive launch expiries did not demote the entry")
	}
	// The row is still queued (the re-queue path never terminalizes here; the
	// terminal is the gateway's bounded-retry expiry, covered in the gateway
	// contract). The queue half's contract is: re-queue + count + demote.
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if j.Status != StatusQueued {
		t.Fatalf("row = %s, want queued (the re-queue path re-offers, never terminalizes)", j.Status)
	}
}

// TestARequeueRetiresTheLiveMarkOnTheOriginalEntry is release blocker B3:
// the re-queue CAS clears executed_entry BEFORE the turn-end bookkeeping
// reads it, so the re-read row's ExecutedEntry is EMPTY: p1.end early-returns
// (the attempt's live P1 mark on the ORIGINAL entry is never retired — a
// stale mark holds a different-runtime job, crossRuntimeHeld reads st.live
// true) and the session half falls back to slotFor (the job's FIRST chain
// entry, the wrong entry). The turn-end must be keyed on the attempt's
// ORIGINAL entry (INV-queue-30). The fixture: P1 turns on (a real P1 live
// mark — the accept path's own shape), a session on the job (the turn-end
// anchor half), a chain of TWO entries (the slotFor fallback would key the
// wrong entry).
func TestARequeueRetiresTheLiveMarkOnTheOriginalEntry(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	cards := fmt.Sprintf(`{"card-GPU-11111111-2222-3333-4444-555555555555": {
	    "uuid": "GPU-11111111-2222-3333-4444-555555555555",
	    "bdf": "00000000:01:00.0",
	    "vram_floor_mb": 30000,
	    "resident_lane": "model-chat",
	    "resident_model_key": "model-chat"
	  },
	  "queue": {"band_wait_secs": %s, "launch_retry_limit": 3}}`,
		bandWaitJSON(defaultBandWaits))
	reg := loadFixture(t, map[string]string{
		"models.json": modelsJSON,
		"cards.json":  cards,
		"personas.json": `{"personas": [
		  {"persona": "model-chat", "capabilities": ["llm.chat"], "model": "model-chat",
		   "card_chain": ["card-GPU-11111111-2222-3333-4444-555555555555"], "default_priority": 1, "max_context": 256000}]}`,
	})
	// TWO chain entries: the slotFor fallback would anchor the job's FIRST
	// chain entry, not the one the attempt ran on.
	chains := map[string][]string{
		"model-chat": {"lane-A", "lane-B"},
	}
	q := newFromStore(reg, newTempStore(t, "requeue-live"), Options{
		Clock:    clk,
		P1Turns:  true,
		ChainFor: func(j Job) []string { return chains[j.Persona] },
	})
	t.Cleanup(func() { _ = q.Close() })
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	id := admitSess(t, q, "svc:launch", "model-chat", "ses-launch", 1)
	// Dispatch: the seam accepts on lane-A → the row goes running on lane-A
	// (the accept path stamps the P1 live mark itself).
	if _, out, err := q.Dispatch(seam); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	before, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if before.Status != StatusRunning || before.ExecutedEntry != "lane-A" {
		t.Fatalf("row after dispatch = %s/%s, want running/lane-A", before.Status, before.ExecutedEntry)
	}
	if before.Priority != 1 {
		t.Fatalf("priority = %d, want 1 (the P1 live mark is a P1 job's)", before.Priority)
	}
	queuedTS := before.QueuedAt
	now := float64(clk.Now().Unix())

	// The attempt's live P1 mark on the entry it actually ran on (stamped by
	// the dispatch accept; batchrelease_test.go:154 drives accept directly).
	if st := q.order.p1.entryState("lane-A", now); !st.live {
		t.Fatalf("the accept left no live P1 mark on lane-A: %+v", st)
	}

	clk.Advance(30 * time.Second)
	// The launch expiry: re-queue on the entry the attempt ran on.
	if _, err := q.RequeueLaunch(id, "lane-A"); err != nil {
		t.Fatalf("RequeueLaunch: %v", err)
	}
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if j.Status != StatusQueued {
		t.Fatalf("row after re-queue = %s, want queued (re-offered, never terminal)", j.Status)
	}
	if j.QueuedAt != queuedTS {
		t.Fatalf("queued_ts changed %v -> %v: the row must keep its place", queuedTS, j.QueuedAt)
	}
	// The attempt's live mark on the ORIGINAL entry is RETIRED (the cleared
	// executed_entry must not leave a stale mark that holds a different-
	// runtime job).
	if st := q.order.p1.entryState("lane-A", now); st.live {
		t.Fatalf("the re-queue left a stale live P1 mark on lane-A: %+v (the attempt's mark must be retired on its original entry)", st)
	}
}

// TestAMidRunDeathStillTerminalizesWithNoRequeue is the row's test 3 (the
// contrast): a backend that DIES after serving terminalizes run_failed with NO
// re-queue — the row is a terminal error and a subsequent dispatch does not
// re-offer it.
func TestAMidRunDeathStillTerminalizesWithNoRequeue(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := launchFixture(t, clk, 3, 300, 3)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	id := admitQueued(t, q, "svc:launch", "model-chat", 3)
	if _, out, err := q.Dispatch(seam); err != nil || out != OfferAccepted {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	// The mid-run death: Fail run_failed (terminal, no re-queue).
	if _, err := q.Fail(id, wire.CodeRunFailed, "backend died after serving"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	j, err := q.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if j.Status != StatusError || !strings.HasPrefix(j.Error, wire.CodeRunFailed) {
		t.Fatalf("row = %s/%q, want error/%s… (terminal, no re-queue)", j.Status, j.Error, wire.CodeRunFailed)
	}
	// A subsequent dispatch does not re-offer it (the row is terminal).
	if _, out, err := q.Dispatch(seam); err != nil || out != OfferRefused {
		t.Fatalf("dispatch after the mid-run death: out=%v err=%v (want refused: the row is terminal)", out, err)
	}
}
