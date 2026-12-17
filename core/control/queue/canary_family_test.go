package queue

// The canary is a conversation inside a session family (operator 2026-11-17:
// "if it is loading and unloading kv to and from ram for every turn flip
// flopping between parent and child this is trash so fix the damn grace
// period").
//
// opencode sends two identities: session_id is the fork ROOT (a parent and
// all its subagents share it) and native_session is the conversation (the
// root conversation's native_session is the session_id itself). Keyed by
// session_id, a parent and a background subagent on one runtime were one
// canary and took turns with no hold. The canary is now the conversation;
// inside the family a non-canary conversation waits in the live window,
// except a new one (no accept on the entry inside residencyChainIdleWindow)
// and the root (a parent never waits for its own subagents).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// admitConv admits a queued job of one conversation (native) of a family
// (session).
func admitConv(t *testing.T, q *Queue, subject, session, native string) string {
	t.Helper()
	v := 1
	r := q.Admit(AdmitInput{Subject: subject, Persona: "model-coding", Priority: &v, SessionID: session, NativeSession: native})
	if r.Error != nil {
		t.Fatalf("admit %s: %v", subject, r.Error)
	}
	return r.Job.JobID
}

// TestFamilyForegroundSubagentNoAddedWait: the parent's turn ends on the task
// call, the subagent starts at once and loops, and the parent's next turn
// starts at once when the subagent returns.
func TestFamilyForegroundSubagentNoAddedWait(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	p1 := admitConv(t, q, "svc:p1", "fam", "fam")
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, p1, "GPU-A") // the task call
	clk.Advance(time.Second)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-sub")
	if got := run(t, q, s); got != sub {
		t.Fatalf("subagent start = %q, want %s at once (a new conversation never waits)", got, sub)
	}
	for i := 0; i < 3; i++ {
		clk.Advance(3 * time.Second)
		endTurn(t, q, s, sub, "GPU-A")
		clk.Advance(time.Second)
		sub = admitConv(t, q, "svc:s-loop", "fam", "fam-sub")
		if got := run(t, q, s); got != sub {
			t.Fatalf("subagent turn %d = %q, want %s", i, got, sub)
		}
	}
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A") // the subagent returns
	clk.Advance(time.Second)
	p2 := admitConv(t, q, "svc:p2", "fam", "fam")
	if got := run(t, q, s); got != p2 {
		t.Fatalf("parent resume = %q, want %s at once (the root never waits for its subagents)", got, p2)
	}
}

// TestFamilyBackgroundSubagentParentKeepsEntry: after the background
// subagent's first turn, the parent keeps the entry through its tool gaps;
// the subagent continues when the parent pauses longer than the window.
func TestFamilyBackgroundSubagentParentKeepsEntry(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	p := admitConv(t, q, "svc:p1", "fam", "fam")
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, p, "GPU-A") // spawns the background subagent
	clk.Advance(time.Second)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-bg")
	if got := run(t, q, s); got != sub {
		t.Fatalf("subagent start = %q, want %s", got, sub)
	}
	clk.Advance(time.Second)
	p = admitConv(t, q, "svc:p2", "fam", "fam") // the parent goes on
	clk.Advance(4 * time.Second)
	endTurn(t, q, s, sub, "GPU-A")
	if got := run(t, q, s); got != p {
		t.Fatalf("pick at the subagent's turn end = %q, want the parent %s", got, p)
	}
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s2", "fam", "fam-bg")
	for i := 0; i < 3; i++ {
		clk.Advance(4 * time.Second)
		endTurn(t, q, s, p, "GPU-A")
		if got := run(t, q, s); got != "" {
			t.Fatalf("parent gap %d: pick = %s, want none (the subagent %s waits in the parent's window; pre-fix one session_id was one canary and they took turns)", i, got, sub)
		}
		clk.Advance(2 * time.Second)
		p = admitConv(t, q, "svc:p-loop", "fam", "fam")
		if got := run(t, q, s); got != p {
			t.Fatalf("parent turn %d = %q, want %s", i, got, p)
		}
	}
	clk.Advance(4 * time.Second)
	endTurn(t, q, s, p, "GPU-A")
	clk.Advance(5 * time.Second)
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick 5 s into the parent's pause = %s, want none (the window is 7 s)", got)
	}
	clk.Advance(2 * time.Second)
	if got := run(t, q, s); got != sub {
		t.Fatalf("pick at the lapse = %q, want the subagent %s", got, sub)
	}
}

// TestFamilyBackgroundSiblingsCluster: two background siblings run in
// clusters, not turn by turn: once the second has started, it keeps the entry
// through its tool gaps and the first continues when it pauses.
func TestFamilyBackgroundSiblingsCluster(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	a := admitConv(t, q, "svc:a1", "fam", "fam-a")
	run(t, q, s)
	clk.Advance(time.Second)
	b := admitConv(t, q, "svc:b1", "fam", "fam-b")
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, a, "GPU-A")
	if got := run(t, q, s); got != b {
		t.Fatalf("pick = %q, want the new sibling %s", got, b)
	}
	clk.Advance(time.Second)
	a = admitConv(t, q, "svc:a2", "fam", "fam-a")
	for i := 0; i < 3; i++ {
		clk.Advance(3 * time.Second)
		endTurn(t, q, s, b, "GPU-A")
		if got := run(t, q, s); got != "" {
			t.Fatalf("sibling gap %d: pick = %s, want none (%s waits in its sibling's window)", i, got, a)
		}
		clk.Advance(2 * time.Second)
		b = admitConv(t, q, "svc:b-loop", "fam", "fam-b")
		if got := run(t, q, s); got != b {
			t.Fatalf("sibling turn %d = %q, want %s", i, got, b)
		}
	}
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, b, "GPU-A")
	clk.Advance(30 * time.Second)
	if got := run(t, q, s); got != a {
		t.Fatalf("pick at the lapse = %q, want %s", got, a)
	}
}

// TestFamilyOtherFamilyHeldBehindSubagent: across families the Q1 rule holds
// with the subagent as the canary, and the other family's accept never takes
// a live window.
func TestFamilyOtherFamilyHeldBehindSubagent(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-sub")
	run(t, q, s)
	clk.Advance(time.Second)
	other := admitConv(t, q, "svc:o1", "other", "other")
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A")
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick = %s, want none (another family waits in the subagent's window)", got)
	}
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s2", "fam", "fam-sub")
	if got := run(t, q, s); got != sub {
		t.Fatalf("pick = %q, want %s", got, sub)
	}
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A")
	clk.Advance(30 * time.Second)
	if got := run(t, q, s); got != other {
		t.Fatalf("pick at the lapse = %q, want %s", got, other)
	}
}

// finalAnswer completes a running job without a tool follow-up (the
// conversation finished and returned) and frees the entry.
func finalAnswer(t *testing.T, q *Queue, s *chainSeam, id string) {
	t.Helper()
	if _, err := q.CompleteWith(id, map[string]any{"ok": true}, false, "model-coding"); err != nil {
		t.Fatalf("CompleteWith(%s): %v", id, err)
	}
	s.busy["GPU-A"] = false
}

// TestFamilyForegroundResumeGoesAtOnce: the parent resumes a subagent that
// returned its final answer inside residencyChainIdleWindow; the subagent's
// first job goes at once (the local preset reuses subagents by sessionID).
// Before, it was not "new" and waited out the parent's window.
func TestFamilyForegroundResumeGoesAtOnce(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	p := admitConv(t, q, "svc:p1", "fam", "fam")
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, p, "GPU-A") // the task call
	clk.Advance(time.Second)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-sub")
	run(t, q, s)
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A")
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s2", "fam", "fam-sub")
	run(t, q, s)
	clk.Advance(3 * time.Second)
	finalAnswer(t, q, s, sub) // the subagent returns
	clk.Advance(time.Second)
	p = admitConv(t, q, "svc:p2", "fam", "fam")
	if got := run(t, q, s); got != p {
		t.Fatalf("parent resume = %q, want %s", got, p)
	}
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, p, "GPU-A") // a task call resuming the same subagent
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s3", "fam", "fam-sub")
	if got := run(t, q, s); got != sub {
		t.Fatalf("resumed subagent = %q, want %s at once (it had returned; it is not in a tool loop)", got, sub)
	}
}

// TestFamilyCancelledThenResumedGoesAtOnce: a subagent cancelled mid-loop
// (a cancelled terminal is no follow-up, whatever its flag) goes at once when
// it is started again.
func TestFamilyCancelledThenResumedGoesAtOnce(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-sub")
	run(t, q, s)
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A") // mid-loop
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s2", "fam", "fam-sub")
	run(t, q, s)
	clk.Advance(2 * time.Second)
	ev := wire.Result{JobID: sub, Status: wire.ResultStatusCancelled, ToolFollowup: true, ExecutedRuntime: "model-coding", Payload: json.RawMessage(`null`)}
	if _, err := q.CompleteResult(ev); err != nil {
		t.Fatalf("CompleteResult(cancelled): %v", err)
	}
	s.busy["GPU-A"] = false
	clk.Advance(time.Second)
	p := admitConv(t, q, "svc:p1", "fam", "fam") // the parent takes the entry
	run(t, q, s)
	clk.Advance(5 * time.Second)
	endTurn(t, q, s, p, "GPU-A")
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s3", "fam", "fam-sub")
	if got := run(t, q, s); got != sub {
		t.Fatalf("resumed subagent = %q, want %s at once (cancelled mid-loop is not a tool loop)", got, sub)
	}
}

// TestFamilyBackgroundMidLoopStillHeld: a subagent whose last turn ended with
// a tool call is in its loop and still waits in the parent's window.
func TestFamilyBackgroundMidLoopStillHeld(t *testing.T) {
	t.Parallel()
	q, s, clk := gapHarness(t, defaultBandWaits)
	sub := admitConv(t, q, "svc:s1", "fam", "fam-bg")
	run(t, q, s)
	clk.Advance(time.Second)
	p := admitConv(t, q, "svc:p1", "fam", "fam")
	clk.Advance(3 * time.Second)
	endTurn(t, q, s, sub, "GPU-A") // a tool call: mid-loop
	if got := run(t, q, s); got != p {
		t.Fatalf("pick = %q, want the parent %s", got, p)
	}
	clk.Advance(time.Second)
	sub = admitConv(t, q, "svc:s2", "fam", "fam-bg")
	clk.Advance(4 * time.Second)
	endTurn(t, q, s, p, "GPU-A")
	if got := run(t, q, s); got != "" {
		t.Fatalf("pick in the parent's gap = %s, want none (%s is mid-loop)", got, sub)
	}
}
