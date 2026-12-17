package arbiter

import "testing"

// TestExternalRequesterQueuesBehindManagedTurnAndGrace: the operator's yield
// law (2026-10-31): an EXTERNAL (unit-less) lease caller goes into the queue
// like any other job — cooperative-yield while a managed holder owns the
// card, respecting "finish the current turn and grace". It never preempts the
// managed holder with a flip/stop (the class that killed the coder's backend).
func TestExternalRequesterQueuesBehindManagedTurnAndGrace(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)

	managed := a.Acquire(req("coder", 1, 1000))
	if managed.State != "granted" {
		t.Fatalf("managed acquire = %q, want granted", managed.State)
	}

	ext := req("persona-a", 1, 1001)
	ext.Unit = "" // an external lease caller (unit-less)
	res := a.Acquire(ext)
	if res.State == "granted" {
		t.Fatalf("external acquire flipped a managed holder off its card: %+v", res)
	}

	// The managed holder survives the external attempt: its own idempotent
	// re-acquire (the turn continuation) still answers, never re-fetched as
	// a steal — the current turn and its grace continue untouched.
	again := a.Acquire(req("coder", 1, 1000))
	if again.State != "granted" {
		t.Fatalf("managed holder lost its card to an external attempt: %q", again.State)
	}
	if hold := a.nextFlipHold(fixtureCard, &holder{id: "persona-a-1", role: ""}, a.now()); !hold.IsZero() {
		t.Fatalf("an external holder was minted a grace window (%v) — it must finish and yield to same prio", hold)
	}
	if hold := a.nextFlipHold(fixtureCard, &holder{id: "coder", role: "card-a-q6"}, a.now()); hold.IsZero() {
		t.Fatalf("the managed (coder) holder must keep its grace window")
	}
}
