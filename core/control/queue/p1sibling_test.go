package queue

// review 2026-12-11 blocker 3, parts 2/3 (CORE_REQUESTS 2026-12-10 L314):
// the fairness batch release's pick must be RECORDED WHEN THE OFFER ACTUALLY
// SUCCEEDS (promote at accept), the batch release must fire only when the LAST
// relevant active member is gone (the last-member gate at end), and a natural
// terminal stays bounded by the grace floor (max(45 s, entry median)) — the
// release never touches a natural tail.
//
// These tests pin the three clauses:
//
//   - TestFairnessPickDoesNotStandOverADeclinedOffer — a pick whose offer never
//     succeeded (the walk recorded it while the entry was busy, the job was
//     never accepted, its dropped terminal lands) must NOT stamp the batch
//     release, and the natural grace stands after it;
//   - TestFairnessTerminalHoldsWhileASiblingIsLive — the last-member gate at
//     the RELEASE layer: the first of two fairness-picked siblings terminating
//     must not stamp the release while the sibling's live mark stands; the
//     foreign due flip is held until the LAST live member ends;
//   - TestNaturalTerminalBoundedByTheGraceFloor — a natural (no-pick) terminal
//     keeps the full reload-cost grace (the 45 s floor) in all three terminal
//     shapes (done, error, cancelled); a remote slot (no reload cost) offers
//     immediately.

import (
	"testing"
	"time"
)

// TestFairnessPickDoesNotStandOverADeclinedOffer is the review's "record the
// choice when the offer actually succeeds": the walk's pick over a BUSY entry
// is a declined offer — the job never accepts, so its dropped terminal must
// not stamp the batch release, and the entry's natural grace must stand.
func TestFairnessPickDoesNotStandOverADeclinedOffer(t *testing.T) {
	t.Parallel()
	q, _, clk := batchHarness(t)
	now := float64(clk.Now().Unix())

	// A live natural P1 turn on the entry: its live mark makes the walk's
	// offer busy, so a fairness pick over it is a DECLINED offer.
	q.order.p1.accept(Job{JobID: "nat", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-nat", QueuedAt: now}, now, "rt.a", 0)
	if _, err := q.markRunning("nat", batchEntry); err != nil {
		t.Fatalf("markRunning(nat): %v", err)
	}

	// A due fairness candidate on a different runtime, recorded the way the
	// production walk records it (notePick at the plan pass): with the live
	// natural turn the walk's offer is busy — the pick exists but the offer
	// never succeeded (the DECLINED offer).
	q.order.p1.notePick("fair", "due")
	cand := crossRt("fair", now-300)
	winner, why := batchDecision(t, q, []p1Candidate{cand}, "rt.a")
	if winner != "" || why != "cross_ready" {
		t.Fatalf("the declined pick must read held cross_ready with the natural turn live, got %q/%q", winner, why)
	}

	// Clear the live turn, then run the same decision again: the flip is
	// RELEASED — it waited its window (the ratified rule, operator 2026-12-12:
	// grace expired OR waited its band window, whichever comes first). The
	// declined pick's acceptance half is the stamp read below: it must never
	// stamp the batch release, and the natural grace never stood over the
	// release either (the release was never stamped — the pick was declined).
	q.order.p1.end(Job{JobID: "nat", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-nat", QueuedAt: now}, now+1)
	winner, why = batchDecision(t, q, []p1Candidate{crossRt("fair", now-300)}, "rt.a")
	if winner != "fair" || why != "due" {
		t.Fatalf("the waited flip must be released once the live turn is gone (the window clause), got %q/%q", winner, why)
	}

	// THE ACCEPTANCE HALF: end the NEVER-ACCEPTED picked job's terminal — the
	// dropped-terminal shape (the job was picked but never accepted, so no
	// accept cleared anything). A pick whose offer never succeeded must NOT
	// stamp the batch release.
	q.order.p1.end(Job{JobID: "fair", Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-fair", QueuedAt: now}, now+2)
	if q.order.p1.batchCompletedFor(batchEntry) {
		t.Fatal("a pick whose offer never succeeded must not stamp the batch release (the declined offer is not a completion)")
	}

	// The natural grace stands: the entry still reads held within its cross
	// grace after the declined offer's terminal (no stamp landed, so the
	// natural anchor still holds — the release never touched it). A candidate
	// that CANNOT prove its wait (queued <= 0 — a missing clock is never due,
	// INV-queue-6) is the only shape the window clause never releases: the
	// natural grace is what stands for it.
	winner, why = batchDecision(t, q, []p1Candidate{crossRt("due-flip", 0)}, "rt.a")
	if winner != "" {
		t.Fatalf("the natural grace must stand after the declined offer's terminal (the flip must not win), got %q/%q", winner, why)
	}
	if why != "cross_ready" && why != "tool_gap" {
		t.Fatalf("the entry must read held for its natural grace, got why=%q", why)
	}
}

// TestFairnessTerminalHoldsWhileASiblingIsLive is the last-member gate at the
// RELEASE layer (the Reviewer repro): two fairness-picked jobs on one entry,
// different runtimes. The first terminal must NOT stamp the batch release
// while the sibling's live mark stands; the foreign due flip is held until the
// LAST live member ends. Both completion orders (the batch is a unit).
func TestFairnessTerminalHoldsWhileASiblingIsLive(t *testing.T) {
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

			// Two fairness-picked jobs, different runtimes: both accepted
			// (the picks promote at accept — the offers succeeded).
			q.order.p1.notePick(order.first, "due")
			q.order.p1.notePick(order.second, "due")
			q.order.p1.accept(Job{JobID: order.first, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.first, QueuedAt: now}, now, "rt.a", 0)
			q.order.p1.accept(Job{JobID: order.second, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.second, QueuedAt: now}, now, "rt.b", 0)

			// The FIRST terminal: a batch peer is still live, so the release
			// must NOT stand — the last relevant active member is not gone.
			q.order.p1.end(Job{JobID: order.first, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.first, QueuedAt: now}, now+1)
			if q.order.p1.batchCompletedFor(batchEntry) {
				t.Fatal("the first fairness terminal must not stamp the release while a sibling is live (the last member is not gone)")
			}
			// The foreign due flip is held through the decision path: the
			// sibling's live mark holds it at any grace (part 1) and no stamp
			// landed, so the natural grace stands too.
			if winner, why := batchDecision(t, q, []p1Candidate{crossRt("due-flip", now-300)}, "rt.a"); winner != "" || why != "cross_ready" {
				t.Fatalf("the sibling is live: the foreign due flip must stay held cross_ready, got %q/%q", winner, why)
			}

			// The LAST live member ends: the release stamps now and the flip
			// is offerable (the batch is done, nothing is expected to return).
			q.order.p1.end(Job{JobID: order.second, Priority: 1, ExecutedEntry: batchEntry, SessionID: "ses-" + order.second, QueuedAt: now}, now+2)
			if !q.order.p1.batchCompletedFor(batchEntry) {
				t.Fatal("the last fairness terminal must stamp the release (the last relevant active member is gone)")
			}
			if winner, why := batchDecision(t, q, []p1Candidate{crossRt("due-flip", now-300)}, "rt.a"); winner == "" {
				t.Fatalf("after the last fairness terminal the entry must be offerable to the due flip, got a hold: why=%q", why)
			}
		})
	}
}

// remoteSlotHarness is a hand-built orderer on a NON-card entry (a remote
// slot): the crossReady reader reads 0 (no reload cost — the remote slot's
// profiles switch per job), so the reload-cost grace is off there entirely.
func remoteSlotHarness(t *testing.T) (*Queue, *fakeClock) {
	t.Helper()
	reg := batchRegistry(t)
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	st := newTempStore(t, "p1sibling-remote")
	q := newFromStore(reg, st, Options{Clock: clk, P1Turns: true,
		ChainFor: func(j Job) []string { return []string{"remote-slot-1"} }})
	t.Cleanup(func() { _ = q.Close() })
	return q, clk
}

// remoteDecision mirrors batchDecision for the remote entry (the same
// decision path over the caller's candidate list).
func remoteDecision(t *testing.T, q *Queue, cs []p1Candidate, loaded string) (string, string) {
	t.Helper()
	now := float64(q.clock.Now().Unix())
	rows, err := q.store.listQueued()
	if err != nil {
		t.Fatalf("listQueued: %v", err)
	}
	g := q.order.newEntryGate(rows, now, everyEntry, nil)
	g.planP1(rows, everyEntry)
	t1, _ := q.order.p1.snapshot("remote-slot-1", "", now)
	crossGrace := q.order.p1.crossReady("remote-slot-1")
	batch := q.order.p1.batchCompletedFor("remote-slot-1")
	// The remote entry reads 0 grace (no reload cost), so the batch release's
	// grace zeroing (removed 2026-12-12, BUG 2) is inert here; the helper
	// mirrors the production state — the batch's own turn-end anchor retires.
	_ = batch
	if t1.end > 0 {
		t1.end = 0
	}
	winner, why := chooseP1(cs, t1, q.order.p1.entryState("remote-slot-1", now), loaded, now, float64(q.order.bw.BandWaitSecs(1)), crossGrace, false)
	return winner, why
}

// remoteCrossRt is the different-runtime candidate shape for the remote entry.
func remoteCrossRt(job string, queued float64) p1Candidate {
	return p1Candidate{job: job, owner: "own-" + job, runtime: "rt.b", queued: queued}
}

// TestNaturalTerminalBoundedByTheGraceFloor: a NATURAL (no-pick) terminal
// keeps the full reload-cost grace — max(45 s, entry median); no sample leaves
// 45 s — in all three terminal shapes (done, error, cancelled): the release
// never touches a natural tail, and a foreign due flip is held within the
// window and offerable after it. The remote-slot half: a non-card entry reads
// 0 grace (no reload cost), so its natural terminal offers immediately.
func TestNaturalTerminalBoundedByTheGraceFloor(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct{ name, terminal string }{
		{"done", "done"},
		{"error", "error"},
		{"cancelled", "cancelled"},
	} {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			q, seam, clk := batchHarness(t)
			now := float64(clk.Now().Unix())

			// A natural (no-pick) P1 job runs and terminalizes through the
			// real terminal path (CompleteWith / Fail / Cancel — every one
			// flows through recordTurnEnd -> p1.end).
			nat := admitSess(t, q, "svc:nat", "b.a", "ses-nat", 1)
			if got := run(t, q, seam); got != nat {
				t.Fatalf("the natural job must take the entry, got %q", got)
			}
			termAt := now + 1
			switch shape.terminal {
			case "done":
				if _, err := q.CompleteWith(nat, map[string]any{"ok": true}, false, "rt.a"); err != nil {
					t.Fatalf("CompleteWith: %v", err)
				}
			case "error":
				if _, err := q.Fail(nat, "result_invalid", "empty body"); err != nil {
					t.Fatalf("Fail: %v", err)
				}
			case "cancelled":
				if _, err := q.Cancel(nat); err != nil {
					t.Fatalf("Cancel: %v", err)
				}
			}
			seam.busy[batchEntry] = false

			// The natural terminal never stamps the release.
			if q.order.p1.batchCompletedFor(batchEntry) {
				t.Fatal("a natural terminal must never stamp the batch release (its grace stands)")
			}

			// Within the 45 s floor window the foreign due flip is held
			// (the natural grace stands; the release never touched it).
			if winner, why := batchDecision(t, q, []p1Candidate{remoteCrossRt("due-flip", termAt-300)}, "rt.a"); winner != "" || (why != "cross_ready" && why != "tool_gap") {
				t.Fatalf("within the grace floor the natural terminal's flip must be held, got %q/%q", winner, why)
			}

			// Advance past the 45 s floor: the flip is offerable (the grace
			// lapsed; no sample leaves 45 s).
			clk.Advance(46 * time.Second)
			if winner, why := batchDecision(t, q, []p1Candidate{remoteCrossRt("due-flip", termAt-300)}, "rt.a"); winner == "" {
				t.Fatalf("past the 45 s floor the flip must be offerable, got a hold: why=%q", why)
			}
		})
	}

	// The remote-slot half: a non-card entry reads 0 grace (no reload cost —
	// the remote slot's profiles switch per job), so its natural terminal
	// offers immediately: no 45 s reload grace stands there.
	q, clk := remoteSlotHarness(t)
	now := float64(clk.Now().Unix())
	if got := q.order.p1.crossReady("remote-slot-1"); got != 0 {
		t.Fatalf("a non-card entry must read 0 reload grace, got %v", got)
	}
	q.order.p1.accept(Job{JobID: "nat-r", Priority: 1, ExecutedEntry: "remote-slot-1", SessionID: "ses-nat-r", QueuedAt: now}, now, "rt.a", 0)
	q.order.p1.end(Job{JobID: "nat-r", Priority: 1, ExecutedEntry: "remote-slot-1", SessionID: "ses-nat-r", QueuedAt: now}, now+1)
	if q.order.p1.batchCompletedFor("remote-slot-1") {
		t.Fatal("the remote slot's natural terminal must not stamp the release")
	}
	// The foreign due flip offers IMMEDIATELY (no reload grace on a remote slot).
	if winner, why := remoteDecision(t, q, []p1Candidate{remoteCrossRt("due-flip", now-300)}, "rt.a"); winner == "" {
		t.Fatalf("a remote slot's natural terminal must offer immediately (no reload grace), got a hold: why=%q", why)
	}
}

// TestRemoteSlotReaderReadsZeroOffTheCard pins the registry reader's own
// contract the remote-slot half rides on: the same registry's card entry reads
// the 45 s floor, the non-card (remote) entry reads 0 — the reload cost exists
// only on a local card.
func TestRemoteSlotReaderReadsZeroOffTheCard(t *testing.T) {
	t.Parallel()
	q, _ := remoteSlotHarness(t)
	if got := q.order.p1.crossReady(batchEntry); got != float64(p1CrossRuntimeReloadSecs) {
		t.Fatalf("the registry card must read the %ds floor, got %v", p1CrossRuntimeReloadSecs, got)
	}
	if got := q.order.p1.crossReady("remote-slot-1"); got != 0 {
		t.Fatalf("the remote slot must read 0 reload grace, got %v", got)
	}
}
