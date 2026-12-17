package queue

// Turn-end anchor completeness (FINISH_PLAN CO-7, lane-b F1/F3): the
// follow-up grace is a property of a job that RAN, not of a flag. Every
// terminal a run produces anchors its session's turn end (a done result
// whatever its tool_followup flag, a typed cancelled result), and only an
// ACCEPTED offer makes a session the entry's canary. Each test fails before
// the fix: the loss shape (the older foreign row wins on FIFO because no
// window is live) is produced by a lost flag, by a typed cancel, and by a
// refused offer respectively.
//
// Timeline of the two anchor tests: the session's turn is accepted at t0 (its
// accept window runs to t0+12), ends at t0+20 (the turn-end window runs to
// t0+50), and at t0+21 an older foreign job and the session's follow-up queue
// in the same second. Only the turn-end anchor can rank the follow-up first.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// contestAfterTurnEnd runs the shared timeline around end (the turn's
// terminal at t0+20) and returns the contested pick and the follow-up's id.
func contestAfterTurnEnd(t *testing.T, end func(q *Queue, turn string)) (picked, followup string) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)

	turn := admitSess(t, q, "svc:turn", "model-coding", "ses-op", 3)
	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != turn {
		t.Fatalf("turn dispatch = (%s,%v), want %s accepted", id, out, turn)
	}
	clk.Advance(20 * time.Second)
	end(q, turn)

	clk.Advance(time.Second)
	admitSess(t, q, "svc:foreign", "model-coding", "ses-other", 3)
	followup = admitSess(t, q, "svc:followup", "model-coding", "ses-op", 3)
	picked, out := dispatchAccept(t, q)
	if out != OfferAccepted {
		t.Fatalf("contested dispatch outcome = %v, want accepted", out)
	}
	return picked, followup
}

// TestTurnEndAnchorsWithoutToolFollowupFlag: a done result that lost its
// tool_followup flag (live: a follow-up row carried 0) still opens the window.
func TestTurnEndAnchorsWithoutToolFollowupFlag(t *testing.T) {
	t.Parallel()
	picked, followup := contestAfterTurnEnd(t, func(q *Queue, turn string) {
		if _, err := q.CompleteWith(turn, map[string]any{"ok": true}, false, "model-coding"); err != nil {
			t.Fatalf("CompleteWith: %v", err)
		}
	})
	if picked != followup {
		t.Fatalf("contested pick = %s, want the session's follow-up %s (a done turn anchors whatever its flag)", picked, followup)
	}
}

// TestCancelledResultAnchorsTurnEnd: the actor's typed cancelled result (an
// ESC mid-run) keeps the session's grace like any turn end.
func TestCancelledResultAnchorsTurnEnd(t *testing.T) {
	t.Parallel()
	picked, followup := contestAfterTurnEnd(t, func(q *Queue, turn string) {
		ev := wire.Result{JobID: turn, Status: wire.ResultStatusCancelled, Payload: json.RawMessage(`null`)}
		if _, err := q.CompleteResult(ev); err != nil {
			t.Fatalf("CompleteResult(cancelled): %v", err)
		}
	})
	if picked != followup {
		t.Fatalf("contested pick = %s, want the session's follow-up %s (a cancelled-with-result turn anchors)", picked, followup)
	}
}

// TestRefusedOfferDoesNotBecomeTheCanary: with no live window, a job picked
// and offered but answered busy or refused never ran, so its session must not
// become the entry's canary; its accept, later, does.
func TestRefusedOfferDoesNotBecomeTheCanary(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newHarness(t, clk)
	job := admitSess(t, q, "svc:x", "model-coding", "ses-x", 3)
	row, err := q.Get(job)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	canary := func() string {
		q.order.rankMu.Lock()
		defer q.order.rankMu.Unlock()
		return q.order.canarySession[q.order.slotFor(*row)]
	}

	for _, seam := range []*countingSeam{{busy: true}, {}} {
		if _, out, err := q.Dispatch(seam); err != nil || out == OfferAccepted || seam.calls == 0 {
			t.Fatalf("Dispatch = (%v,%v) calls=%d, want an offer that was not accepted", out, err, seam.calls)
		}
		if got := canary(); got != "" {
			t.Fatalf("canary after a non-accepted offer = %q, want none", got)
		}
		clk.Advance(time.Minute) // past the refusal cooldown
	}

	if id, out := dispatchAccept(t, q); out != OfferAccepted || id != job {
		t.Fatalf("dispatch = (%s,%v), want %s accepted", id, out, job)
	}
	if got := canary(); got != "ses-x" {
		t.Fatalf("canary after the accept = %q, want ses-x", got)
	}
}
