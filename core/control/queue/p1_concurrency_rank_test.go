package queue

// The within-P1 concurrency rank (operator ruling 2026-12-06): on a CONCURRENT
// entry (model-q4 only — a serial card never reaches the busy budget path), the
// concurrency slots carry an internal rank 1.1 coder-512K > 1.2 coder-256K >
// 1.3 non-coder (Persona-A QC, chat, batch). When a coder is QUEUED on the entry,
// a non-coder may take at most ONE slot: "exclude persona-a from taking more than
// one slot when coders are queued to take the slots".
//
// The owning layer is the KV budget gate (Queue.budgetRoom in queue.go): a
// non-coder joining a busy entry is refused when a non-coder already occupies
// a slot AND coders are queued. A coder is never gated by the cap (it is the
// protected room). The scope is structural: only a concurrent model declares
// kv_budget_tokens + max_concurrent_jobs > 1, so a serial card never reaches it.
//
// These tests call Queue.budgetRoom DIRECTLY (the gate the dispatch walk and the
// canary gate both mirror), so each is non-vacuous: removing the cap flips the
// gate's answer. A dispatch-level integration test pins the end-to-end outcome
// (the coder is picked, the second non-coder stays queued) on top.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// rankRegistry: the operator's card-1 shape with a TRUE non-coder Persona-A persona.
// "big" = 512K coder (llm.coding, max_context 512000), "mid" = 256K coder
// (llm.coding, max_context 256000), "qc" = non-coder Persona-A (llm.chat +
// llm.vision, NO max_context, so it charges the model's default_route_context
// 256000 — exactly like the live personaA-photo-qc).
func rankRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{"model-b":{"id":"model-b","path":"/m","quantization":"Q","context":512000,"kv_type":"K","size_bytes":1,"vision":true,"max_concurrent_jobs":3,"kv_budget_tokens":768000,"default_route_context":256000}}}`,
		"cards.json":  budgetCardsJSON,
		"personas.json": `{"personas":[
			{"persona":"big","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":512000},
			{"persona":"mid","capabilities":["llm.coding"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3,"max_context":256000},
			{"persona":"qc","capabilities":["llm.chat","llm.vision"],"model":"model-b","card_chain":["card-GPU-11111111-2222-3333-4444-555555555555"],"default_priority":3}
		]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	reg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return reg
}

// rankHarness: one concurrent entry over the rank registry with P1 turns on.
func rankHarness(t *testing.T, storeName string) (*Queue, *budgetSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := rankRegistry(t)
	store := newTempStore(t, storeName)
	q := newFromStore(reg, store, Options{Clock: clk, P1Turns: true,
		ChainFor: func(j Job) []string {
			return []string{"card-GPU-11111111-2222-3333-4444-555555555555"}
		}})
	t.Cleanup(func() { _ = q.Close() })
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"
	seam := &budgetSeam{
		busy:      map[string]bool{entry: false},
		load:      map[string]int{entry: 0},
		occupant:  map[string]string{},
		occupants: map[string][]string{},
		reg:       reg,
	}
	return q, seam, clk
}

// TestNonCoderRefusedWhenCoderQueuedAndNonCoderRunning is the operator's
// acceptance case: one Persona-A (non-coder) runs, a coder queues, and a SECOND
// Persona-A tries to join. budgetRoom must REFUSE the second Persona-A: a non-coder
// already occupies a slot AND coders are queued, so the cap (max 1 non-coder
// slot) refuses it. Without the cap it would be admitted on the plain budget
// (256K running + 256K incoming = 512K <= 768K) and crowd the coder out.
// Non-vacuous: removing the cap flips the gate to admit.
func TestNonCoderRefusedWhenCoderQueuedAndNonCoderRunning(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-refuse")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// One Persona-A (non-coder) runs.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A coder queues (triggers the cap).
	_ = admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second Persona-A tries to join while the coder is queued.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	qc2j, err := q.Get(qc2)
	if err != nil {
		t.Fatalf("Get qc2: %v", err)
	}
	if got := q.budgetRoom(*qc2j, entry, seam.EntryJobs); got {
		t.Fatalf("budgetRoom(second Persona-A) = true (admitted), want false — a non-coder already occupies a slot AND coders are queued, so the cap (max 1 non-coder slot) refuses it")
	}
}

// TestCoderNotGatedByCap pins that a CODER is never gated by the cap: a second
// coder joining a busy entry is budget-gated only by the plain budget, not by
// the non-coder cap. A 256K coder runs and a 512K coder queues; a second 256K
// coder joins. The 256K join must be ADMITTED on the plain budget (256K running
// + 256K incoming = 512K <= 768K) — the cap must not charge it.
func TestCoderNotGatedByCap(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-coder-free")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A 256K coder runs.
	mid := admitSess(t, q, "svc:mid", "mid", "ses-mid", 1)
	if _, err := q.markRunning(mid, entry); err != nil {
		t.Fatalf("markRunning mid: %v", err)
	}
	setOccupant(t, q, seam, mid)

	// A 512K coder queues (triggers the cap for non-coders).
	_ = admitSess(t, q, "svc:big", "big", "ses-big", 1)

	// A second 256K coder joins. It is a CODER, so the cap must not gate it:
	// plain budget 256K running + 256K incoming = 512K <= 768K, so it is admitted.
	second := admitSess(t, q, "svc:mid2", "mid", "ses-mid2", 1)
	secondJ, err := q.Get(second)
	if err != nil {
		t.Fatalf("Get second: %v", err)
	}
	if got := q.budgetRoom(*secondJ, entry, seam.EntryJobs); !got {
		t.Fatalf("budgetRoom(second coder) = false (refused), want true — a coder is never gated by the non-coder cap; plain budget 256K+256K=512K <= 768K admits it")
	}
}

// TestNoQueuedCoderMeansNoCap pins the negative: with NO coder queued, the cap
// does not fire. One Persona-A runs, a second Persona-A queues (no coder anywhere):
// the second Persona-A is budget-admitted on the plain sum (256K running + 256K
// incoming = 512K <= 768K).
func TestNoQueuedCoderMeansNoCap(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-no-coder")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// One Persona-A runs.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A second Persona-A queues. No coder anywhere.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	qc2j, err := q.Get(qc2)
	if err != nil {
		t.Fatalf("Get qc2: %v", err)
	}
	if got := q.budgetRoom(*qc2j, entry, seam.EntryJobs); !got {
		t.Fatalf("budgetRoom(second Persona-A, no coder queued) = false (refused), want true — no coder queued, so the cap does not fire; plain budget 256K+256K=512K <= 768K admits it")
	}
}

// TestTwoCodersPlusOneNonCoderFits is the operator's key case: two 256K coders
// run (512K committed), a coder queues (triggers the cap), and a Persona-A tries
// to join. The cap allows ONE non-coder slot, and 0 non-coders are running, so
// the Persona-A is ADMITTED on the plain budget (512K running + 256K incoming =
// 768K <= 768K). Three concurrent: 2 coders + 1 Persona-A. This is the case that
// was over-held by the old budget-sum reservation.
func TestTwoCodersPlusOneNonCoderFits(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-3concurrent")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// Two 256K coders run (512K committed).
	mid1 := admitSess(t, q, "svc:mid1", "mid", "ses-mid1", 1)
	if _, err := q.markRunning(mid1, entry); err != nil {
		t.Fatalf("markRunning mid1: %v", err)
	}
	setOccupant(t, q, seam, mid1)
	mid2 := admitSess(t, q, "svc:mid2", "mid", "ses-mid2", 1)
	if _, err := q.markRunning(mid2, entry); err != nil {
		t.Fatalf("markRunning mid2: %v", err)
	}
	setOccupant(t, q, seam, mid2)

	// A coder queues (triggers the cap for non-coders).
	_ = admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A Persona-A tries to join. 0 non-coders are running, so the cap allows it.
	// Plain budget: 512K (two coders) + 256K (Persona-A) = 768K <= 768K → admitted.
	qc := admitQueued(t, q, "svc:qc", "qc", 1)
	qcj, err := q.Get(qc)
	if err != nil {
		t.Fatalf("Get qc: %v", err)
	}
	if got := q.budgetRoom(*qcj, entry, seam.EntryJobs); !got {
		t.Fatalf("budgetRoom(Persona-A, 2 coders running) = false (refused), want true — 0 non-coders running, so the cap allows 1; plain budget 512K+256K=768K <= 768K admits it (3 concurrent: 2 coders + 1 Persona-A)")
	}
}

// TestSecondNonCoderRefusedWhenCodersQueued pins the cap's boundary: two 256K
// coders run, a coder queues, and a SECOND Persona-A tries to join (one Persona-A
// already runs). The cap refuses: a non-coder already occupies a slot AND
// coders are queued. This is the "more than one slot" exclusion.
func TestSecondNonCoderRefusedWhenCodersQueued(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-2nd-persona-a")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// Two 256K coders run (512K committed).
	mid1 := admitSess(t, q, "svc:mid1", "mid", "ses-mid1", 1)
	if _, err := q.markRunning(mid1, entry); err != nil {
		t.Fatalf("markRunning mid1: %v", err)
	}
	setOccupant(t, q, seam, mid1)
	mid2 := admitSess(t, q, "svc:mid2", "mid", "ses-mid2", 1)
	if _, err := q.markRunning(mid2, entry); err != nil {
		t.Fatalf("markRunning mid2: %v", err)
	}
	setOccupant(t, q, seam, mid2)

	// One Persona-A runs (256K committed). Total: 768K.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A coder queues (triggers the cap).
	_ = admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second Persona-A tries to join. A non-coder already occupies a slot AND
	// coders are queued, so the cap refuses it.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)
	qc2j, err := q.Get(qc2)
	if err != nil {
		t.Fatalf("Get qc2: %v", err)
	}
	if got := q.budgetRoom(*qc2j, entry, seam.EntryJobs); got {
		t.Fatalf("budgetRoom(second Persona-A, 1 Persona-A + 2 coders running) = true (admitted), want false — a non-coder already occupies a slot AND coders are queued, so the cap (max 1 non-coder slot) refuses it")
	}
}

// TestNonCoderCannotCrowdOutAQueuedCoder is the end-to-end integration pin:
// one Persona-A runs, a coder queues, a second Persona-A queues. The dispatch picks
// the coder (a non-coder is never preferred over a queued coder here), and the
// second Persona-A stays queued. This is the operator's watched symptom
// ("persona-a qc still holds you") resolved at the entry level.
func TestNonCoderCannotCrowdOutAQueuedCoder(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-crowdout")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// One Persona-A (non-coder) runs.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A coder queues.
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second Persona-A tries to join while the coder is queued.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)

	// The coder is the pick; the second Persona-A stays queued.
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != coder {
		t.Fatalf("dispatch = (%q, %v), want the queued coder %q — a non-coder must not crowd it out", id, out, coder)
	}
	if got := status(t, q, qc2); got != StatusQueued {
		t.Fatalf("the second Persona-A = %v, want queued (a non-coder already occupies a slot AND coders are queued, so the cap refuses it)", got)
	}
}

// TestConcurrencyRankRefusalIsNamedAndObservable is the observability pin the
// operator asked for (2026-12-06: "that doesnt log if and WHY it got waited or
// cannot on demand for debugging"). When the within-P1 concurrency cap refuses a
// non-coder, the refusal must NAME itself: the dispatch_hold evidence line must
// carry reason=concurrency_rank_deferred, and the on-demand WaitHolds() read must
// return the same reason. Before the fix the gate held the job with no recorded
// reason (every flag false, no WHY); this test fails on that old behavior.
func TestConcurrencyRankRefusalIsNamedAndObservable(t *testing.T) {
	// The standard logger is shared with the other trace tests.
	buf := withCapturedLog(t)
	q, seam, _ := rankHarness(t, "rank-observable")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// One Persona-A (non-coder) runs.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A coder queues (triggers the cap for non-coders).
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second Persona-A tries to join while the coder is queued: the cap refuses it.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 1)

	// One dispatch pass: the coder is the pick; the second Persona-A is held.
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != coder {
		t.Fatalf("dispatch = (%q, %v), want the queued coder %q", id, out, coder)
	}
	if got := status(t, q, qc2); got != StatusQueued {
		t.Fatalf("the second Persona-A = %v, want queued", got)
	}

	// ON-DEMAND read: WaitHolds() must name the refusal.
	holds := q.WaitHolds()
	w, ok := holds[qc2]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the held Persona-A %s (got %v)", qc2, holds)
	}
	if w.Reason != string(ConcurrencyRankDeferred) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q — the refusal must name WHY the job waits", qc2, w.Reason, ConcurrencyRankDeferred)
	}

	// LOG read: the dispatch_hold evidence line must carry the named reason.
	found := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "dispatch_hold job="+qc2+" ") {
			if !strings.Contains(line, "reason=concurrency_rank_deferred") {
				t.Fatalf("dispatch_hold line does not name the refusal: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no dispatch_hold line for the held Persona-A %s in:\n%s", qc2, buf.String())
	}
}

// TestChainHoldFillsUnnamedHoldWithBudgetRefusal is the 2026-12-07 live shape
// (operator: "I saw held on a coder job and a persona-a-qc at p2 running" on the
// card-1, same runtime): a NON-CODER P2 job is refused by the concurrency rank
// (a non-coder already occupies a slot AND coders are queued), so its whole
// chain is busy and the chain hold names NOTHING for a merely-busy entry —
// the display read used to return an empty reason for it (every flag false,
// no WHY). The pass must fill the job's WaitHold with the gate's named refusal
// so the operator can see WHY it waits. Non-vacuous: without the fill the
// WaitHold reason is empty and this test fails on the old behavior.
func TestChainHoldFillsUnnamedHoldWithBudgetRefusal(t *testing.T) {
	t.Parallel()
	q, seam, _ := rankHarness(t, "rank-unnamed-hold")
	entry := "card-GPU-11111111-2222-3333-4444-555555555555"

	// A non-coder (qc) runs on the entry.
	qc1 := admitQueued(t, q, "svc:qc1", "qc", 1)
	if _, err := q.markRunning(qc1, entry); err != nil {
		t.Fatalf("markRunning qc1: %v", err)
	}
	setOccupant(t, q, seam, qc1)

	// A coder queues (triggers the cap for non-coders) and is the pick.
	coder := admitSess(t, q, "svc:coder", "big", "ses-coder", 1)

	// A second non-coder (qc2) queues. The cap refuses it: a non-coder already
	// occupies a slot AND coders are queued. Its chain is busy, so the chain
	// hold names nothing — the fill must name the budget refusal.
	qc2 := admitQueued(t, q, "svc:qc2", "qc", 2)

	// One dispatch pass: the coder is the pick; qc2 is held by the cap.
	id, out := dispatchBudget(t, q, seam)
	if out != OfferAccepted || id != coder {
		t.Fatalf("dispatch = (%q, %v), want the queued coder %q", id, out, coder)
	}
	if got := status(t, q, qc2); got != StatusQueued {
		t.Fatalf("qc2 = %v, want queued (the cap refuses it)", got)
	}

	// ON-DEMAND read: the unnamed chain hold must be FILLED with the gate's
	// named refusal — the reason the operator could not see on 2026-12-07.
	holds := q.WaitHolds()
	w, ok := holds[qc2]
	if !ok {
		t.Fatalf("WaitHolds() has no entry for the held non-coder %s (got %v)", qc2, holds)
	}
	if w.Reason != string(ConcurrencyRankDeferred) {
		t.Fatalf("WaitHolds()[%s].Reason = %q, want %q — the pass must fill an unnamed chain hold with the budget gate's named refusal (the 2026-12-07 live shape)", qc2, w.Reason, ConcurrencyRankDeferred)
	}
}
