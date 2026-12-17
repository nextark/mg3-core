package queue

import (
	"testing"
	"time"
)

// Per-lane advance under refusal cooldown (INV-queue-8 pacing made per-job +
// INV-queue-15 no head-of-line blocking).
//
// The operator's design law: "even if something is queued for the card-2 the Device-A
// can still work." A job whose offers keep being refused (its card is held)
// must COOL DOWN and let selection pick a peer on another chain — instead of
// being re-picked every pass and churning the dispatcher (which head-of-line
// starved every other lane). The cooldown is paced (INV-queue-8) and lapses;
// the refused job dispatches once its card accepts.
func TestRefusalCooldownLetsPeerChainsDispatch(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{
		"model-coding": {"GPU-A"},
		"bg.bg":     {"GPU-B"},
	})
	seam := newChainSeam()

	// j1 is admitted first (older) on chain GPU-A; j2 second on chain GPU-B.
	j1 := admitLabeled(t, q, "service:a", "model-coding", "chat.interactive", 3)
	clk.Advance(time.Second) // j1 strictly older than j2 (FIFO within a band)
	j2 := admitLabeled(t, q, "service:b", "bg.bg", "chat.interactive", 3)

	// Pass 1: GPU-A is held (every offer answers Busy). j1 is tried (oldest),
	// refused, and cools down. Nothing dispatches; j1 stays queued.
	seam.offersBusy = true
	if id, out := dispatchChain(t, q, seam); out == OfferAccepted {
		t.Fatalf("dispatch = (%s,%v), want no dispatch (GPU-A busy at offer)", id, out)
	}
	if got := status(t, q, j1); got != StatusQueued {
		t.Fatalf("j1 status = %v, want queued (a busy offer never fails the job)", got)
	}

	// Pass 2: the card is free again — but j1 is still cooling. The PEER on
	// the other chain must dispatch now (per-lane advance; no head-of-line
	// starvation of a different card).
	seam.offersBusy = false
	id, out := dispatchChain(t, q, seam)
	if out != OfferAccepted || id != j2 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) — the peer chain must dispatch while j1 cools", id, out, j2)
	}
	if got := lastEntry(t, seam); got != "GPU-B" {
		t.Fatalf("dispatched to %q, want GPU-B", got)
	}

	// Pass 3: once the cooldown lapses, j1 dispatches to its own card.
	clk.Advance(2 * time.Second)
	id, out = dispatchChain(t, q, seam)
	if out != OfferAccepted || id != j1 {
		t.Fatalf("dispatch = (%s,%v), want (%s, OfferAccepted) after the cooldown", id, out, j1)
	}
	if got := lastEntry(t, seam); got != "GPU-A" {
		t.Fatalf("dispatched to %q, want GPU-A", got)
	}
}
