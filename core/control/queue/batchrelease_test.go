package queue

// The fairness-driven batch release (CORE_REQUESTS 2026-12-10 L314, operator
// ruling: "if fairness drains queue, it probably should not hold the card for
// grace afterwards and just give it the fuck back" + "It should batch whatever
// fairness things it wants to run and then immediately release").
//
// The live evidence of the same day: a band-window-due P1 job ran its ~1.4 s
// turn on the loaded runtime — and the entry then stayed held for the full
// reload-cost grace (the 12-10 journal: `loaded=card-b-model-1 grace_s=120` for a
// 1.4 s job). A fairness-drained turn is the queue's OWN choice to take the
// card; after its batch completes, no post-turn grace or residency hold stands
// on the entry: the next candidate (same or different runtime) is offered on
// the pass right after the last completion.
//
// What the release NEVER touches: a still-LIVE generation (any slot's P1 turn
// generating) is never interrupted by a due peer — the existing live-mark
// cross-hold stands; and a NATURAL turn end (no due batch) keeps its grace
// exactly as before (the cross_ready hold over a recently-quieted entry).

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// batchEntry is the one entry every scenario below runs on (the deployed
// keyed-object card id the persona chains reference).
const batchEntry = "card-GPU-11111111-2222-3333-4444-555555555555"

// batchRegistry: two P1 coding personas over one card — rt.a (the loaded
// runtime) and rt.b (the flip) — and the card's resident lane is rt.a, so
// reg.Card(entry) resolves and the crossReady reader reads the reload-cost
// grace's 60 s floor (the same fixture shape as the cross-ready trace test).
func batchRegistry(t *testing.T) *config.Registry {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"models.json": `{"models":{
		  "rt.a": {"id":"rt.a","path":"/m/a.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000},
		  "rt.b": {"id":"rt.b","path":"/m/b.gguf","quantization":"Q4_K","context":4096,"kv_type":"q8_0","size_bytes":1000000}}}`,
		"cards.json": `{
		  "` + batchEntry + `": {"uuid":"GPU-11111111-2222-3333-4444-555555555555","bdf":"00000000:01:00.0","vram_floor_mb":30000,"resident_lane":"rt.a","resident_model_key":"rt.a"},
		  "queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas":[
		  {"persona":"b.a","capabilities":["llm.coding"],"model":"rt.a","card_chain":["` + batchEntry + `"],"default_priority":1,"max_context":256000},
		  {"persona":"b.b","capabilities":["llm.coding"],"model":"rt.b","card_chain":["` + batchEntry + `"],"default_priority":1,"max_context":256000}]}`,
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

// batchHarness: a queue on the two-runtime registry with P1 turns on and the
// card reporting rt.a loaded (the loaded-profile seam).
func batchHarness(t *testing.T) (*Queue, *chainSeam, *fakeClock) {
	t.Helper()
	reg := batchRegistry(t)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	st := newTempStore(t, "batchrelease")
	profiles := &loadedProfile{loaded: map[string]string{batchEntry: "rt.a"}}
	q := newFromStore(reg, st, Options{Clock: clk, P1Turns: true, Profiles: profiles,
		ChainFor: func(j Job) []string { return []string{batchEntry} }})
	t.Cleanup(func() { _ = q.Close() })
	return q, newChainSeam(), clk
}

// batchDecision: one pass's entry-gate state (the pass machinery), planP1 over
// the queued rows, and the entry's P1 decision for one candidate list — the
// same decision path the dispatch pass runs, pinned at the entry. The decision
// reads the release THROUGH planP1's own gate — a direct chooseP1 re-read would
// bypass it. At a batch completion the candidate list names the next candidate;
// planP1's own pick over the queued rows is not this candidate list, so the
// decision is taken over `cs` with the entry's release state the gate hands it:
// the batch's OWN turn-end anchor retires (planP1's release for the tail,
// L314), and the cross-ready reload-cost grace reads its NATURAL value — the
// 2026-12-12 BUG 2 ruling: the fairness release was ruled for jobs that
// fairness-ended (waited their window — the window clause releases them); a
// freshly-arrived challenger keeps the reload-cost floor (the 20:31 hole).
func batchDecision(t *testing.T, q *Queue, cs []p1Candidate, loaded string) (string, string) {
	t.Helper()
	now := float64(q.clock.Now().Unix())
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	g := q.order.newEntryGate(rows, now, everyEntry, nil)
	g.planP1(rows, everyEntry)
	t1, _ := q.order.p1.snapshot(batchEntry, "", now)
	crossGrace := q.order.p1.crossReady(batchEntry)
	batch := q.order.p1.batchCompletedFor(batchEntry)
	// The batch's own turn-end anchor reads QUIET-PAST-GRACE at the same
	// instant (planP1's release): the completion stamped end() at its own
	// completion, so its anchor IS a post-completion grace.
	if batch && t1.end > 0 {
		t1.end = 0
	}
	winner, why := chooseP1(cs, t1, q.order.p1.entryState(batchEntry, now), loaded, now, float64(q.order.bw.BandWaitSecs(1)), crossGrace, false)
	return winner, why
}

// sameRt is the same-runtime candidate shape: a queued P1 job for rt.a.
func sameRt(job string, queued float64) p1Candidate {
	return p1Candidate{job: job, owner: "own-" + job, runtime: "rt.a", queued: queued}
}

// crossRt is the different-runtime candidate shape: a queued P1 job for rt.b.
func crossRt(job string, queued float64) p1Candidate {
	return p1Candidate{job: job, owner: "own-" + job, runtime: "rt.b", queued: queued}
}

// queuedAt reads a queued job's admission time (the candidate's `queued`).
func queuedAt(t *testing.T, q *Queue, jobID string) float64 {
	t.Helper()
	j, err := q.Get(jobID)
	if err != nil {
		t.Fatalf("Get(%s): %v", jobID, err)
	}
	return j.QueuedAt
}

// TestDueBatchReleasesTheEntryAtBatchCompletion is the row's acceptance: a
// band-window-due job for the loaded runtime runs its ~1.5 s turn, queued
// same-runtime peers and one different-runtime peer wait, and the pass right
// after the LAST completion of the due batch offers the entry to the next
// candidate — zero post-completion grace/residency hold. At HEAD the entry's
// turn-end anchor sits inside the reload-cost grace and the decision reads
// cross_ready (`grace_s=60`), so this fails before the fix.
func TestDueBatchReleasesTheEntryAtBatchCompletion(t *testing.T) {
	t.Parallel()
	// NO log capture: log.Writer is process-global, and this package's capture
	// helper (withCapturedLog) races every other log-reading test's window —
	// a captured buffer here contaminates TestConcurrencyRankRefusalIsNamedAnd
	// Observable's evidence read. The test's evidence is its decision and
	// dispatch reads, not log lines; failure messages carry the state.
	q, seam, clk := batchHarness(t)

	// The incident shape: the incumbent runtime (rt.a) had a P1 turn that ends
	// and the entry goes quiet — a NATURAL turn end 30 s ago, inside the
	// reload-cost grace. (The incumbent's own activity is what the 12-10
	// journal showed held: `loaded=card-b-model-1 grace_s=120` for a 1.4 s job.)
	now := float64(clk.Now().Unix())
	q.order.p1.accept(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 40}, now-40, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 40}, now-30)

	// The band-window-due job: queued 300 s ago (W(1)), the same runtime, the
	// fairness pick. It runs its ~1.5 s turn through the real dispatch path.
	due := admitSess(t, q, "svc:due", "b.a", "ses-due", 1)
	clk.Advance(300 * time.Second)
	if got := run(t, q, seam); got != due {
		t.Fatalf("the due job must take the entry, got %q", got)
	}
	// The batch's queued peers: same runtime (the fairness cohort) and one
	// different-runtime flip candidate, queued before the completion.
	clk.Advance(time.Second)
	peer := admitSess(t, q, "svc:peer", "b.a", "ses-peer", 1)
	clk.Advance(time.Second)
	flip := admitSess(t, q, "svc:flip", "b.b", "ses-flip", 1)
	// The last completion of the due batch: ~1.5 s of work done. The pick the
	// walk made for `due` was reason=due (the fairness pick) — its completion
	// stamps the entry's batch release.
	if _, err := q.CompleteWith(due, map[string]any{"ok": true}, false, "rt.a"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	seam.busy[batchEntry] = false

	// THE DECISION RIGHT AFTER THE LAST COMPLETION: the entry is offerable to
	// the next candidate. The same-runtime peer is never cross-held and IS
	// offered; the different-runtime flip is FRESH (queued seconds ago — it has
	// not waited its window), so the 2026-12-12 BUG 2 ruling holds it by the
	// natural reload-cost grace floor ("the release was ruled for jobs that
	// fairness-ended (waited their window); a freshly arrived job must keep the
	// 45 s floor"). At the grace lapse it is offered — the fresh-side release.
	cs := []p1Candidate{sameRt(peer, queuedAt(t, q, peer)), crossRt(flip, queuedAt(t, q, flip))}
	winner, why := batchDecision(t, q, cs, "rt.a")
	if winner != peer {
		t.Fatalf("the same-runtime tail peer must be offered right after the due batch completes, got %q (why=%s)", winner, why)
	}
	// A FRESH cross-runtime candidate is held by the natural floor (the 20:31
	// shape without the batch: the zeroing is gone, BUG 2).
	freshOnly := []p1Candidate{crossRt(flip, queuedAt(t, q, flip))}
	if winner, why := batchDecision(t, q, freshOnly, "rt.a"); winner != "" || why != "cross_ready" {
		t.Fatalf("a fresh cross-runtime challenger must keep the reload-cost floor after the batch completes, got %q/%q (the 20:31 defect)", winner, why)
	}
	// Advance to the grace lapse: the fresh flip is offered (the grace release —
	// "whichever comes first", the earlier release for a challenger that has not waited).
	clk.Advance(time.Duration(p1CrossRuntimeReloadSecs+10) * time.Second)
	if winner, why := batchDecision(t, q, freshOnly, "rt.a"); winner != flip {
		t.Fatalf("at the grace lapse the fresh flip must be offered, got %q/%q", winner, why)
	}

	// The end-to-end proof: the pass right after the completion OFFERS the
	// entry to the same-runtime tail peer — the fairness drain released the
	// tail. The flip's release is the grace lapse above (the fresh side) or its
	// window (the waited side, TestBatchReleaseOffersAWaitedChallenger): the
	// release stands for jobs that fairness-ended, never a fresh flip (BUG 2).
	if got := run(t, q, seam); got != peer {
		t.Fatalf("the pass right after the batch completion must offer the entry to the same-runtime tail peer, got %q (want %s)", got, peer)
	}
}

// TestFairnessCompletionDoesNotDisableTheLiveSiblingHold is review
// 2026-12-11 blocker 3's end-to-end proof: accepting two P1 jobs on an entry —
// a fairness-picked one and a LIVE sibling on a different runtime — and
// completing only the fairness job stamps the entry's batch release (its cross
// grace reads 0). The release must NOT disable the live-sibling check: a foreign
// due waiter for the sibling's runtime stays held (cross_ready) while the sibling
// is still live, and may run only after the LAST fairness terminal. At HEAD the
// entry-wide batchCompleted + the crossRuntimeHeld crossGrace<=0 short-circuit
// produced winner="due-flip" for the sibling's runtime with the sibling live.
func TestFairnessCompletionDoesNotDisableTheLiveSiblingHold(t *testing.T) {
	t.Parallel()
	q, seam, clk := batchHarness(t)
	now := float64(clk.Now().Unix())

	// The fairness-picked job on the loaded runtime (rt.a): it runs and completes
	// through the real path, stamping the entry's batch release.
	fair := admitSess(t, q, "svc:fair", "b.a", "ses-fair", 1)
	clk.Advance(300 * time.Second) // make it band-window due so the walk fairness-picks it
	if got := run(t, q, seam); got != fair {
		t.Fatalf("the fairness-picked job must take the entry, got %q", got)
	}
	// The LIVE sibling on a DIFFERENT runtime (rt.b): a second P1 accept that is
	// still generating when the fairness job completes.
	sib := admitSess(t, q, "svc:sib", "b.b", "ses-sib", 1)
	q.order.p1.accept(Job{JobID: sib, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-sib", QueuedAt: now}, now, "rt.b", 0)

	// The fairness job completes. The sibling (rt.b) is STILL LIVE, so the
	// last-member gate (review 2026-12-11 blocker 3 part 3) PARKS the
	// release: the stamp does NOT fire while a relevant active member is live.
	if _, err := q.CompleteWith(fair, map[string]any{"ok": true}, false, "rt.a"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	seam.busy[batchEntry] = false
	if q.order.p1.batchCompletedFor(batchEntry) {
		t.Fatal("the fairness completion must NOT stamp the release while a sibling is live (the last member is not gone)")
	}

	// THE BLOCKER-3 DECISION: a foreign due waiter for the SIBLING's runtime
	// (rt.b) must stay held while the sibling is live — the live-sibling check
	// stands at any grace. The candidate is a different-runtime flip (rt.b over
	// the entry whose loaded runtime is rt.a), due, with rt.b live on a slot.
	// At HEAD the entry-wide batchCompleted + the crossRuntimeHeld
	// crossGrace<=0 short-circuit let this flip win.
	flipCand := crossRt("due-flip", now-300)
	winner, why := batchDecision(t, q, []p1Candidate{flipCand}, "rt.a")
	if winner != "" {
		t.Fatalf("blocker 3: a foreign due flip must NOT take the entry while a different-runtime sibling is LIVE (winner=%q why=%q)", winner, why)
	}
	if why != "cross_ready" {
		t.Fatalf("blocker 3: the held flip must read cross_ready (the live-sibling hold stands at zero grace), got why=%q", why)
	}

	// After the sibling's terminal (the LAST live P1 on the entry), the live
	// hold is gone. The sibling's own end is a NATURAL turn end (it carried no
	// fairness pick), so it retires the parked release and keeps its own grace
	// exactly as before — the release never stands over a natural turn's tail
	// (the drain is over; a natural tail is fresh activity). The proof here is
	// the entry's state: the live mark is cleared (no slot generating).
	q.order.p1.end(Job{JobID: sib, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-sib", QueuedAt: now}, now+1)
	if st := q.order.p1.entryState(batchEntry, now+1); st.live {
		t.Fatal("the entry must read not-live after the sibling's terminal (the last live P1 ended)")
	}
	if q.order.p1.batchCompletedFor(batchEntry) {
		t.Fatal("a natural (pick-less) terminal must retire the parked release (the drain is over; its grace stands)")
	}
}

// TestFairnessBatchReleasesAfterTheLastTerminalBothOrders is review
// 2026-12-11 blocker 3's acceptance: a fairness batch of TWO picked jobs on one
// entry. The release (the entry reads QUIET-PAST-GRACE) stands through the pass
// right after the LAST completion — a batch's own peers never retire it, and the
// release fires only once the last fairness terminal lands. Exercised in BOTH
// completion orders (the batch is a unit; the order its members finish in must
// not change when the entry frees).
func TestFairnessBatchReleasesAfterTheLastTerminalBothOrders(t *testing.T) {
	t.Parallel()
	for _, order := range []struct {
		name          string
		first, second string
	}{
		{"A then B", "fair-a", "fair-b"},
		{"B then A", "fair-b", "fair-a"},
	} {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			q, _, clk := batchHarness(t)
			now := float64(clk.Now().Unix())

			// Two fairness-picked P1 jobs accepted on the entry (the batch's
			// members). Both carry a fairness pick (the walk picked them).
			q.order.p1.notePick(order.first, "due")
			q.order.p1.notePick(order.second, "due")
			q.order.p1.accept(Job{JobID: order.first, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.first, QueuedAt: now}, now, "rt.a", 0)
			q.order.p1.accept(Job{JobID: order.second, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.second, QueuedAt: now}, now, "rt.a", 0)

			// The FIRST completion: a batch peer is still live, so the
			// last-member gate PARKS the release — it does NOT stand over the
			// peer, and the entry still reads held by the live peer (the
			// live-mark cross-hold, part 1).
			q.order.p1.end(Job{JobID: order.first, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.first, QueuedAt: now}, now+1)
			if q.order.p1.batchCompletedFor(batchEntry) {
				t.Fatalf("the first fairness completion must NOT stamp the release while the batch peer is live (the last member is not gone)")
			}
			// The peer is still live: a foreign due flip is held.
			flip := crossRt("due-flip", now-300)
			if winner, why := batchDecision(t, q, []p1Candidate{flip}, "rt.a"); winner != "" {
				t.Fatalf("the batch's peer is still live: a foreign due flip must stay held (winner=%q why=%q)", winner, why)
			}

			// The LAST fairness terminal: the parked release fires and the
			// entry frees (no live P1 remains). The same due flip is then
			// offerable.
			q.order.p1.end(Job{JobID: order.second, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.second, QueuedAt: now}, now+2)
			if st := q.order.p1.entryState(batchEntry, now+2); st.live {
				t.Fatal("the entry must read not-live after the last fairness terminal")
			}
			if !q.order.p1.batchCompletedFor(batchEntry) {
				t.Fatalf("the last fairness terminal must fire the parked release (the last relevant active member is gone)")
			}
			if winner, why := batchDecision(t, q, []p1Candidate{flip}, "rt.a"); winner == "" {
				t.Fatalf("after the last fairness terminal the entry must be offerable to the due flip, got a hold: why=%q", why)
			}
		})
	}
}

// TestLiveGenerationIsNeverInterruptedByADuePeer is the negative control: a
// LIVE generation on the entry (a P1 turn still generating — any slot's live
// mark) is never interrupted by a due different-runtime peer. The release must
// not weaken the existing cross-hold for active turns: the due flip is held
// (cross_ready) while the entry reads live.
func TestLiveGenerationIsNeverInterruptedByADuePeer(t *testing.T) {
	t.Parallel()
	q, _, clk := batchHarness(t)
	now := float64(clk.Now().Unix())
	// A P1 turn generating on the entry: the accept stamps the live mark.
	q.order.p1.accept(Job{JobID: "live-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-live", QueuedAt: now - 40}, now-40, "rt.a", 0)
	// A due different-runtime peer (waited W(1)) — the 19:02 flip shape: it
	// must NOT flip an entry whose P1 turn is still generating.
	cross := crossRt("due-flip", now-300)
	winner, why := batchDecision(t, q, []p1Candidate{cross}, "rt.a")
	if winner != "" || why != "cross_ready" {
		t.Fatalf("a due different-runtime peer over a LIVE generation = %q/%q, want (empty)/cross_ready (the live-mark hold stands)", winner, why)
	}
	// The same-runtime peer is never held by the cross-hold (no reload): it
	// takes the entry at its window — unchanged behavior.
	same := sameRt("due-same", now-300)
	winner, why = batchDecision(t, q, []p1Candidate{same}, "rt.a")
	if winner != "due-same" || why != "due" {
		t.Fatalf("a due same-runtime peer = %q/%q, want due-same/due (the fairness ceiling for same-model work is unchanged)", winner, why)
	}
}

// TestNaturalTurnEndKeepsItsGrace: a NATURAL turn end (no due batch) keeps its
// grace exactly as before — the cross_ready hold over a recently-quieted entry
// stands for the measured reload cost (L315's behavior, not weakened by the
// batch release: the release is specific to due-batch completions).
func TestNaturalTurnEndKeepsItsGrace(t *testing.T) {
	t.Parallel()
	q, _, clk := batchHarness(t)
	now := float64(clk.Now().Unix())
	// A natural turn end 30 s ago: no due batch touched the entry.
	q.order.p1.accept(Job{JobID: "nat-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-nat", QueuedAt: now - 40}, now-40, "rt.a", 0)
	q.order.p1.end(Job{JobID: "nat-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-nat", QueuedAt: now - 40}, now-30)
	// A different-runtime candidate: held by the reload-cost grace (the
	// natural turn end's grace stands — the batch release does not apply).
	cross := crossRt("x", now)
	winner, why := batchDecision(t, q, []p1Candidate{cross}, "rt.a")
	if winner != "" || why != "cross_ready" {
		t.Fatalf("a natural turn end must keep its grace: got %q/%q, want (empty)/cross_ready", winner, why)
	}
}

// TestDueBatchReleasesTheResidencyDefer: the residency half — a measured
// multi-10K incumbent residency on the entry and a foreign P4 waiter: the
// due-batch completion releases the residency defer for the next candidate
// (the batch is done, nothing is expected to return), while a NATURAL turn end
// keeps the defer exactly as before.
func TestDueBatchReleasesTheResidencyDefer(t *testing.T) {
	t.Parallel()
	q, _, clk := batchHarness(t)
	now := float64(clk.Now().Unix())
	// The measured incumbent: ses-inc's generation on the entry, 25,000 tokens
	// at ~925 tok/s ≈ 27,027 ms — the multi-10K class (band 2: only P1
	// displaces it). The identity + cost are the feed's join; the telemetry
	// row carries the entry as its card identity (the feed's read).
	inc := Job{JobID: "gen-inc", Persona: "b.a", SessionID: "ses-inc", Priority: 1, Status: StatusDone, QueuedAt: now - 100, FinishedAt: float64(now - 50)}
	if err := q.store.insert(inc, now-50); err != nil {
		t.Fatalf("insert incumbent: %v", err)
	}
	tim := &wire.Timings{
		PromptTokens: 25000, CachedTokens: 0, GeneratedTokens: 10,
		DecodeTPS: 40, PrefillTPS: 925,
		KVClassAtStart: wire.KVClassCold, Model: "rt.a", Card: batchEntry,
	}
	if err := q.store.recordTelemetry("gen-inc", tim); err != nil {
		t.Fatalf("recordTelemetry: %v", err)
	}
	// The foreign P4 waiter: a session of its own, queued, same entry.
	waiter := admitSess(t, q, "svc:w4", "b.a", "ses-w4", 4)
	wj, err := q.Get(waiter)
	if err != nil {
		t.Fatalf("Get(waiter): %v", err)
	}
	// The measured incumbent is NOT the waiter's own work; the P4 does not
	// displace a multi-10K residency on its own (cost band 2). At HEAD the
	// waiter defers — and it must STILL defer while the incumbent's turn is a
	// NATURAL one (no due batch): the release is specific to the batch. The
	// natural defer is the bounded arm's: the first held pass arms it, and the
	// hold spans min(cost, bound) — so this pass arms, a later pass is still
	// held, and the batch release below must retire the memo itself.
	defs := q.order.residencyDefers([]Job{*wj})
	if _, ok := defs[batchEntry]; !ok {
		t.Fatalf("the entry must carry the measured incumbent's residency slot")
	}
	if !q.order.residencyDeferred(*wj, now, defs, nil, false) {
		t.Fatalf("a foreign P4 waiter must defer behind the measured multi-10K incumbent (the natural-turn behavior stands)")
	}
	// THE BATCH RELEASE: a due batch completes on the entry (the incident
	// shape: a P1 job admitted under reason=due runs its turn and completes).
	// The pick the walk makes under a fairness reason stamps the job's release
	// (notePick — the same record the dispatch pass writes); its completion
	// reads the entry QUIET-PAST-GRACE, so the residency defer's memo reads no
	// evidence and the waiter is OFFERABLE.
	due := admitSess(t, q, "svc:bd", "b.a", "ses-bd", 1)
	if _, err := q.markRunning(due, batchEntry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	q.order.p1.notePick(due, "due")
	if _, err := q.CompleteWith(due, map[string]any{"ok": true}, false, "rt.a"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	wj, err = q.Get(waiter)
	if err != nil {
		t.Fatalf("Get(waiter): %v", err)
	}
	defs = q.order.residencyDefers([]Job{*wj})
	if q.order.residencyDeferred(*wj, now, defs, nil, false) {
		t.Fatalf("a due batch's completion must release the residency defer for the next candidate (the batch is done)")
	}
}

// TestBatchReleaseKeepsTheFloorForAFreshChallenger is the 20:31 incident
// end-to-end (operator 2026-12-12, BUG 2): a fairness-due same-runtime job
// completes as the LAST live member (stamping the batch release), a cross-
// runtime job admitted 12 s before the pass is FRESH — it has not waited its
// window — and the pass right after the completion must dispatch NOTHING
// cross-runtime (the flip is held cross_ready; the pre-fix `crossGrace = 0`
// zeroing let the 12 s old job flip the card at +1 s, paying a 572 ms switch
// and a 1143 ms cold prefill). The same-runtime tail peer IS dispatched (the
// release stands for the tail — L314). At the grace lapse the fresh flip
// dispatches (the fresh-side release, "whichever comes first").
func TestBatchReleaseKeepsTheFloorForAFreshChallenger(t *testing.T) {
	t.Parallel()
	q, seam, clk := batchHarness(t)

	// The natural model-q4 turn ends warm: an accepted turn ended ~12 s before
	// the pass (inside the 45 s reload-cost floor) — the entry is warm, the
	// flip has a grace to stand against. The batch pick's accept below stamps
	// lastActive again (the fairness job runs after this), so the grace is
	// measured from the LAST activity — the completion's own end.
	now := float64(clk.Now().Unix())
	q.order.p1.accept(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-12)

	// The fairness-due same-runtime job runs its turn through the real
	// dispatch path (the walk fairness-picks it — reason=due).
	due := admitSess(t, q, "svc:due", "b.a", "ses-due", 1)
	clk.Advance(300 * time.Second)
	if got := run(t, q, seam); got != due {
		t.Fatalf("the due job must take the entry, got %q", got)
	}

	// The fresh cross-runtime challenger is admitted 12 s BEFORE the completion
	// (the 20:31 shape: a different-runtime job accepted with queue_wait_s=12.000).
	clk.Advance(12 * time.Second)
	fresh := admitSess(t, q, "svc:fresh", "b.b", "ses-fresh", 1)

	// The LAST completion of the fairness batch: the pick was reason=due — its
	// completion stamps the entry's batch release AND anchors lastActive at the
	// completion instant (noteP1Activity at the end).
	if _, err := q.CompleteWith(due, map[string]any{"ok": true}, false, "rt.a"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	seam.busy[batchEntry] = false

	// THE 20:31 SHAPE, SOLE CANDIDATE: the completion instant's FIRST pass, with
	// the fresh flip as the ONLY queued candidate, must NOT dispatch it — the
	// natural reload-cost floor stands (the zeroing is gone, BUG 2). This is
	// the zeroing mutation's kill site: a restored zeroing reads grace 0, the
	// cross-hold stands down, and the rotate branch flips it at +0 s; the fixed
	// code reads cross_ready and dispatches nothing. (A same-runtime peer
	// cannot serve as the kill site: beside a warm incumbent it is
	// cohort-excluded from the rotate, so the peer wins whether or not the
	// grace stands — the zeroing is invisible beside it.)
	if got := run(t, q, seam); got != "" {
		t.Fatalf("the pass right after the batch completion must NOT dispatch the fresh flip (the reload-cost floor stands), got %q (the 20:31 defect: the zeroing let it flip)", got)
	}

	// The same-runtime tail peer waits behind (the release's tail): admitted
	// after the completion, the next pass offers it immediately — the release
	// stands for the same-runtime tail (never cross-held).
	peer := admitSess(t, q, "svc:peer", "b.a", "ses-peer", 1)
	if got := run(t, q, seam); got != peer {
		t.Fatalf("the next pass must dispatch the same-runtime tail peer, got %q (want %s)", got, peer)
	}

	// The tail peer's turn ends (the tail is a turn, not a live generation at
	// the lapse pass): its terminal anchors the entry's last activity and the
	// entry reads not-live, so the grace-lapse pass reads the cross-hold, not
	// the tail's own liveness.
	clk.Advance(10 * time.Second)
	endTurn(t, q, seam, peer, batchEntry)

	// Advance to the grace lapse (the natural floor, 45 s from the completion's
	// lastActive): the fresh flip dispatches — the fresh-side release.
	clk.Advance(time.Duration(p1CrossRuntimeReloadSecs) * time.Second)
	if got := run(t, q, seam); got != fresh {
		t.Fatalf("at the grace lapse the fresh flip must dispatch, got %q (want %s)", got, fresh)
	}
}

// TestBatchReleaseOffersAWaitedChallenger is the waited side of the same
// ruling: a cross-runtime job queued W(1) BEFORE the batch completion is
// fairness-ended (it waited its window) — the release stands for it and it is
// dispatched on the pass right after the last completion. Guards against an
// over-fix that zeroes both the grace and the window (starvation).
func TestBatchReleaseOffersAWaitedChallenger(t *testing.T) {
	t.Parallel()
	q, seam, clk := batchHarness(t)
	now := float64(clk.Now().Unix())

	// A natural turn ends warm (the incumbent's last activity inside the floor).
	q.order.p1.accept(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-20, "rt.a", 0)
	q.order.p1.end(Job{JobID: "inc-1", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-inc", QueuedAt: now - 20}, now-12)

	// The waited challenger: queued 300 s ago (the fixture's W(1)) — it has
	// waited its band window before the batch completes.
	waited := admitSess(t, q, "svc:waited", "b.b", "ses-waited", 1)
	clk.Advance(300 * time.Second)

	// The fairness pick: a same-runtime job the walk picks under reason=due
	// (the 20:31 shape's batch member). It runs and completes as the last live
	// member — its pick promotes at accept, its completion stamps the release.
	due := admitSess(t, q, "svc:due", "b.a", "ses-due", 1)
	q.order.p1.notePick(due, "due")
	if _, err := q.markRunning(due, batchEntry); err != nil {
		t.Fatalf("markRunning: %v", err)
	}
	if _, err := q.CompleteWith(due, map[string]any{"ok": true}, false, "rt.a"); err != nil {
		t.Fatalf("CompleteWith: %v", err)
	}
	seam.busy[batchEntry] = false
	if !q.order.p1.batchCompletedFor(batchEntry) {
		t.Fatal("the fairness completion must stamp the batch release")
	}

	// THE PASS RIGHT AFTER THE LAST COMPLETION: the waited challenger is
	// dispatched — the release stands for jobs that fairness-ended (the window
	// clause releases it; the release was never zeroed for it).
	if got := run(t, q, seam); got != waited {
		t.Fatalf("the pass right after the batch completion must dispatch the waited challenger, got %q (want %s — starvation is the over-fix)", got, waited)
	}
}
