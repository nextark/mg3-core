package arbiter

import (
	"testing"
)

//  / W1 count pin : the display path's host-RAM
// queued half (hostRAMQueued) read each standing claim's owner row from the
// store (ownerState — a SQLite point read) ONCE PER CLAIM. The store holds
// exactly one row per owner (INV-arbiter-9), so every claim of one owner
// shares one read — the queue publishes one claim per queued job (a card
// stands ~100 claims, mostly from one owner: the exact fact A5's live-proof
// memo rests on), and A5 already memoized the owner's PROCESS read for this
// very loop. The row read is the half of "read that owner's row and process
// once" (A5) that per-claim still paid: one view of a card standing ~100
// single-owner claims made ~100 point reads of a row that exists once.
// The row is a pure function of the hold on this path (the view writes no
// lease row; the memo clears at the hold's take, beside the ownerLive memo),
// so the read is now memoized per distinct owner per hold: one view reads
// each owner's row once.
//
// The store counts owner-row point reads in ownerStateReads; this pin drives
// ONE ClaimableAll over a card standing SIX claims of one live excluded
// owner and counts the owner-row reads the view makes:
//
//   - AFTER: 1 — the owner's row read once for the hold.
//   - BEFORE: 6 — one point read per standing claim.
//
// Count-based (not allocation or time based), so it holds under -race as
// well. It fails on the old code, where the claim loop read the owner row
// per claim. The queued answer itself is unchanged: all six claims count
// (live owner, exclusion class).
func TestClaimableAllReadsEachOwnerRowOnce(t *testing.T) {
	t.Parallel()
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	// One live excluded owner standing SIX claims on the fixture card: the
	// queue's one-claim-per-queued-job shape (one owner, many jobs).
	seedExcludedOwnerRow(t, a, clk, "owner-a", "excluded-runtime-125b", 1000, 999)
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		if err := a.store.insertClaim(fixtureCard, waitClaim{
			ClaimID: "c:owner-a:" + id, OwnerID: "owner-a", ClientID: "owner-a",
			Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
		}); err != nil {
			t.Fatalf("seed claim %s: %v", id, err)
		}
	}
	base := a.store.ownerStateReads.Load()

	all := a.ClaimableAll()
	rep, ok := all[fixtureCard]
	if !ok || !rep.Reported {
		t.Fatalf("ClaimableAll has no reported entry for the fixture card: %+v", all)
	}
	// The answer is unchanged: every claim of the live excluded owner counts.
	if rep.HostRAM.Queued != 6 {
		t.Fatalf("HostRAM.Queued = %d, want 6 (every claim of the live excluded owner counts)", rep.HostRAM.Queued)
	}
	// The row read: one for the hold (memoized per owner), not six (per claim).
	if got := a.store.ownerStateReads.Load() - base; got != 1 {
		t.Fatalf("one ClaimableAll made %d owner-row reads for six claims of one owner, want 1 (the store holds one row per owner, INV-arbiter-9; the old per-claim loop made 6)", got)
	}
}
