package arbiter

// An `insufficient_vram` answer is a wait, and a wait leaves the requester's
// claim standing (INV-arbiter-11). 2026-11-18 09:42:34 CET, the card-1: Persona-A's
// P2 handoff claim was answered `insufficient_vram` while the card emptied; it
// left no claim, a P4 job was granted 1.7 s later and the claim waited two
// minutes for it (three such answers in twelve hours).

import "testing"

func TestAnInsufficientVRAMAnswerLeavesTheClaimStanding(t *testing.T) {
	t.Parallel()
	a, _, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	vr.free[fixtureCard] = 1000 // the card is still emptying: nothing fits yet

	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	if res := a.Acquire(ext); res.State != refusalKindInsufficientVRAM {
		t.Fatalf("the P2 claim on a card that is still emptying = %q refusal=%+v, want %s", res.State, res.Refusal, refusalKindInsufficientVRAM)
	}

	// The card is empty now. A weaker job does not take it past the claim that waited.
	vr.free[fixtureCard] = 50000
	weak := req("slot", 4, 1000)
	if res := a.Acquire(weak); res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("a P4 job past the P2 claim that was told to wait = %q refusal=%+v, want %s", res.State, res.Refusal, refusalKindHigherPriorityWaiter)
	}
	if res := a.Acquire(ext); res.State != "granted" {
		t.Fatalf("the P2 claim's retry on the empty card = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
}
