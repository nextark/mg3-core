package queue

// The live canary window holds the entry in the turn gap (operator
// 2026-11-17: "I just started a 2nd opencode session on q5 while one is
// running and it is FIFO ... there was zero hold, it just takes turns").
//
// Measured 2026-11-17, two P1 coder sessions on one entry: every turn end
// handed the entry to the other session (A ends 13:34:48, B starts 13:34:48,
// A's follow-up queued 13:34:49 waits for B), a KV swap per turn. The
// canary_followup_deferred hold qualified an entry only while the canary had
// QUEUED work, and in a tool gap it has none yet. The window itself
// (canaryExpiryLocked: 7 s from the canary's accept, 7 s from its turn end —
// ruling 2026-11-24; 12 s / 30 s before) is the hold now; no new clock.

import (
	"testing"
	"time"
)

// gapHarness is one entry (GPU-A) for the coder persona and a two-entry chain
// (GPU-A, GPU-B) for model-chat, over the chain seam: the test marks an entry
// busy while its job runs, as the stream listener does.
func gapHarness(t *testing.T, w [5]int) (*Queue, *chainSeam, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := loadRegistryWithBandWaits(t, w)
	st := newTempStore(t, "gaphold")
	chains := map[string][]string{"model-coding": {"GPU-A"}, "model-chat": {"GPU-A", "GPU-B"}}
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	return q, newChainSeam(), clk
}

// run dispatches one pass and, on an accept, marks the entry busy; it returns
// the picked id ("" when the pass dispatched nothing).
func run(t *testing.T, q *Queue, s *chainSeam) string {
	t.Helper()
	id, out := dispatchChain(t, q, s)
	if id == "" {
		return ""
	}
	if out != OfferAccepted {
		t.Fatalf("offer of %s = %v, want accepted", id, out)
	}
	s.busy[lastEntry(t, s)] = true
	return id
}

// endTurn completes a running job (a done terminal anchors its session's turn
// end, CO-7) and frees the entry.
func endTurn(t *testing.T, q *Queue, s *chainSeam, id, entry string) {
	t.Helper()
	completeToolTurn(t, q, id)
	s.busy[entry] = false
}

// TestCanaryGapHoldWorkedCase is the measured 2026-11-17 window: B is held at
// A's turn end, A's follow-up one second later runs next, and B runs once A
// leaves a gap as long as the window, on a plain pump pass with no other
// event (the pump's fallback poll is that pass).
func TestCanaryGapHoldWorkedCase(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)

	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1) // 13:30:03
	if got := run(t, q, s); got != a1 {
		t.Fatalf("first pick = %q, want %s", got, a1)
	}
	clk.Advance(114 * time.Second) // 13:31:57
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 1)
	if got := run(t, q, s); got != "" {
		t.Fatalf("busy entry dispatched %s", got)
	}
	clk.Advance(171 * time.Second) // 13:34:48: A's turn ends
	endTurn(t, q, s, a1, "GPU-A")
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick at A's turn end = %s, want none (B of no better band holds in A's live window; pre-fix B took the entry here)", got)
	}
	clk.Advance(time.Second) // 13:34:49: A's follow-up
	a2 := admitSess(t, q, "svc:a2", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a2 {
		t.Fatalf("pick = %q, want A's follow-up %s", got, a2)
	}
	clk.Advance(121 * time.Second) // A's next turn end, then a pause
	endTurn(t, q, s, a2, "GPU-A")
	clk.Advance(5 * time.Second)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick 5 s into A's gap = %s, want none (window 7 s)", got)
	}
	clk.Advance(2 * time.Second)
	if got := run(t, q, s); got != b1 {
		t.Fatalf("pick at the window's lapse = %q, want %s (a plain pass releases it)", got, b1)
	}
}

// TestCanaryGapHoldAcceptWindowHolds: right after the canary's accept its 7 s
// window holds a no-better foreign job on a free entry (the window from
// either anchor is the hold), and lapses at 7 s (ruling 2026-11-24; 12 s
// before).
func TestCanaryGapHoldAcceptWindowHolds(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 2)
	if got := run(t, q, s); got != a1 {
		t.Fatalf("first pick = %q, want %s", got, a1)
	}
	s.busy["GPU-A"] = false // an entry that takes a second job
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 2)
	clk.Advance(5 * time.Second)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick 5 s after A's accept = %s, want none", got)
	}
	clk.Advance(2 * time.Second)
	if got := run(t, q, s); got != b1 {
		t.Fatalf("pick at 7 s = %q, want %s", got, b1)
	}
}

// TestCanaryGapHoldStrongerNeverHeld: a strictly stronger band goes at once in
// the canary's gap.
func TestCanaryGapHoldStrongerNeverHeld(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 3)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 2)
	if got := run(t, q, s); got != b1 {
		t.Fatalf("pick = %q, want the stronger %s", got, b1)
	}
}

// TestCanaryGapHoldWeakerHeld: a weaker band holds too (no better than the
// canary's band), and the canary's band is its last accepted job's admitted
// priority when it has nothing queued.
func TestCanaryGapHoldWeakerHeld(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 2)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	admitSess(t, q, "svc:b1", "model-coding", "ses-B", 4)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick = %s, want none (P4 behind a P2 canary's window)", got)
	}
}

// TestCanaryGapHoldStarvedReleased: a job that has waited its band's window
// (W(1) for this P1) goes in the canary's window (INV-queue-6/7).
func TestCanaryGapHoldStarvedReleased(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 1)
	clk.Advance(time.Duration(defaultBandWaits[0]) * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	if got := run(t, q, s); got != b1 {
		t.Fatalf("pick = %q, want the starved %s", got, b1)
	}
}

// TestCanaryGapHoldSessionlessUnchanged: a job with no session id keeps
// today's rule. In the gap (nothing of the canary's queued) it goes; behind
// the canary's queued continuation it waits.
func TestCanaryGapHoldSessionlessUnchanged(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	bare := admitQueued(t, q, "svc:bare", "model-coding", 1)
	a2 := admitSess(t, q, "svc:a2", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a2 {
		t.Fatalf("pick = %q, want the canary's continuation %s ahead of the sessionless job", got, a2)
	}
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a2, "GPU-A")
	if got := run(t, q, s); got != bare {
		t.Fatalf("pick in the gap = %q, want the sessionless %s (today's rule: no queued continuation, no hold)", got, bare)
	}
}

// TestCanaryGapHoldLeavesOtherEntriesFree: the hold is the canary's entry;
// a job whose chain has another free entry takes it instead of waiting.
func TestCanaryGapHoldLeavesOtherEntriesFree(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	c1 := admitSess(t, q, "svc:c1", "model-chat", "ses-C", 1)
	if got := run(t, q, s); got != c1 {
		t.Fatalf("pick = %q, want %s on the other entry", got, c1)
	}
	if e := lastEntry(t, s); e != "GPU-B" {
		t.Fatalf("%s ran on %s, want GPU-B (GPU-A is held for ses-A)", c1, e)
	}
}

// TestCanaryGapHoldNoMutualHold: on one entry the canary's own work is never
// held, so two sessions alternate only through the window: whichever holds
// the entry runs its own follow-up, and the other's waits.
func TestCanaryGapHoldNoMutualHold(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	b1 := admitSess(t, q, "svc:b1", "model-coding", "ses-B", 1)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	a2 := admitSess(t, q, "svc:a2", "model-coding", "ses-A", 1)
	// Both sessions queued at A's turn end: exactly one goes, and it is A.
	if got := run(t, q, s); got != a2 {
		t.Fatalf("pick = %q, want the canary's %s (b1 %s waits)", got, a2, b1)
	}
}

// TestCanaryGapHoldWeakerSessionlessHeld is the measured 2026-11-17 class: a
// weaker job with no session (a mind, a background job, a producer: only the
// coder sends a session) started on the coder's entry 0.1-1.4 s after a P1
// coder turn ended, ten times in one afternoon, and the coder's next turn
// waited 36-234 s for it. In the gap it waits now; it goes when the window
// lapses. A job with no session of a strictly stronger band is never held.
func TestCanaryGapHoldWeakerSessionlessHeld(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	mind := admitQueued(t, q, "svc:mind", "model-coding", 5)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick in the coder's turn gap = %s, want none (a P5 job with no session waits for the P1 window)", got)
	}
	clk.Advance(time.Second) // the coder's follow-up arrives one second after its turn end
	a2 := admitSess(t, q, "svc:a2", "model-coding", "ses-A", 1)
	if got := run(t, q, s); got != a2 {
		t.Fatalf("pick = %q, want the coder's follow-up %s", got, a2)
	}
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a2, "GPU-A")
	clk.Advance(5 * time.Second)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick 5 s after the turn end = %s, want none (the window is 7 s)", got)
	}
	clk.Advance(2 * time.Second)
	if got := run(t, q, s); got != mind {
		t.Fatalf("pick after the window lapsed = %q, want the waiting job %s", got, mind)
	}
}

// TestCanaryGapHoldStrongerSessionlessGoes: pure priority. A job with no
// session of a strictly stronger band than the canary's takes the gap.
func TestCanaryGapHoldStrongerSessionlessGoes(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 3)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	strong := admitQueued(t, q, "svc:strong", "model-coding", 1)
	if got := run(t, q, s); got != strong {
		t.Fatalf("pick = %q, want the P1 job %s (a P3 window never holds P1)", got, strong)
	}
}

// TestCanaryGapHoldWeakerSessionlessTakesAnotherEntry: the hold is the
// canary's entry only; the waiting job takes another free entry of its chain.
func TestCanaryGapHoldWeakerSessionlessTakesAnotherEntry(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a1 := admitSess(t, q, "svc:a1", "model-coding", "ses-A", 1)
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, a1, "GPU-A")
	bg := admitQueued(t, q, "svc:bg", "model-chat", 4)
	if got := run(t, q, s); got != bg {
		t.Fatalf("pick = %q, want %s on the other entry", got, bg)
	}
	if e := lastEntry(t, s); e != "GPU-B" {
		t.Fatalf("%s ran on %s, want GPU-B (GPU-A is held for ses-A)", bg, e)
	}
}

// The turn gap releases a job of the canary's band only when it is due ON THE
// ENTRY BEING DECIDED (INV-queue-6: a job for the runtime an entry just
// switched away from counts its wait there from that switch). The hold read
// due and the aged band on the job's first chain entry instead: a job that
// had waited its window for a busy first entry took a later entry inside
// another conversation's turn gap, 20 s after that entry had switched away
// from the job's runtime (2026-12-01 audit, QA-4).
func TestCanaryGapHoldReadsDueOnTheEntryBeingDecided(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	chains := map[string][]string{"model-coding": {"GPU-B"}, "model-chat": {"GPU-A", "GPU-B"}}
	card := &entryCard{loaded: map[string]string{}} // what each entry reports loaded
	q := newFromStore(loadRegistryWithBandWaits(t, defaultBandWaits), newTempStore(t, "gapentry"),
		Options{Clock: clk, Profiles: card, ChainFor: func(j Job) []string { return chains[j.Persona] }})
	t.Cleanup(func() { _ = q.Close() })
	s := newChainSeam("GPU-A") // the first entry of chat's chain is taken throughout

	k := admitSess(t, q, "svc:k", "model-chat", "ses-K", 3)
	if got := run(t, q, s); got != k || lastEntry(t, s) != "GPU-B" {
		t.Fatalf("first pick = %q on %s, want %s on GPU-B", got, lastEntry(t, s), k)
	}
	card.loaded["GPU-B"] = "model-chat"
	j := admitSess(t, q, "svc:j", "model-chat", "ses-J", 3)
	clk.Advance(time.Duration(defaultBandWaits[2]-10) * time.Second)
	if _, err := q.Complete(k, map[string]string{"ok": "1"}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	s.busy["GPU-B"] = false
	c := admitSess(t, q, "svc:c", "model-coding", "ses-A", 2)
	if got := run(t, q, s); got != c {
		t.Fatalf("pick = %q, want the band-2 coder turn %s", got, c)
	}
	card.loaded["GPU-B"] = "model-coding" // GPU-B switched away from chat's runtime
	run(t, q, s)                       // a pass observes the switch
	clk.Advance(20 * time.Second)      // j has waited its window for GPU-A, and 20 s on GPU-B
	endTurn(t, q, s, c, "GPU-B")
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick at the coder's turn end = %s, want none: j is not due on GPU-B, the entry being decided", got)
	}
	clk.Advance(8 * time.Second)
	if got := run(t, q, s); got != j {
		t.Fatalf("pick after the window = %q, want %s", got, j)
	}
}
