package queue

import (
	"testing"
	"time"
)

// TestUnplaceableTopJobsNeverStarveAFreshPeer reproduces the live 2026-10-31
// monopoly at the pick level: two PAST-STARVATION-BOUND jobs whose offers are
// always busy (their entries read free but cannot take them — the wedged
// actor / dead remote class) must NOT keep winning the pick over a fresh P1
// peer on another chain. Operator law: "no GPU idle while work is queued";
// the 2026-10-30 ruling: "A refused job must leave the selection line so
// other jobs and the other lane keep flowing" (queue.py:660).
func TestUnplaceableTopJobsNeverStarveAFreshPeer(t *testing.T) {
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newChainHarness(t, clk, map[string][]string{
		"model-chat":   {"GPU-A", "remote-device-b"},
		"bg.bg":     {"GPU-B", "remote-device-b"},
		"model-coding": {"GPU-C"},
	})
	seam := newChainSeam()
	// The unplaceable class: their entries READ free (chain_ok stays true —
	// never a silent hold) but every offer answers busy.
	seam.refusing = map[string]bool{"GPU-A": true, "GPU-B": true, "remote-device-b": true}

	old1 := admitLabeled(t, q, "svc:old1", "model-chat", "chat.interactive", 1)
	old2 := admitLabeled(t, q, "svc:old2", "bg.bg", "chat.interactive", 1)
	clk.Advance(3600 * time.Second) // both are past-bound starved top losers

	// The fresh coder P1 arrives; its entry GPU-C is free and accepts.
	coder := admitLabeled(t, q, "svc:coder", "model-coding", "chat.interactive", 1)

	var got string
	for i := 0; i < 6; i++ {
		if id, out := dispatchChain(t, q, seam); out == OfferAccepted {
			got = id
			break
		}
	}
	if got != coder {
		t.Fatalf("dispatch after 6 passes = %q, want %q (unplaceable past-bound losers must park off the selection line; old1=%s old2=%s)",
			got, coder, old1[:16], old2[:16])
	}
}
