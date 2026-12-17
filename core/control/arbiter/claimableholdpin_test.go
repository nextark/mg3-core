package arbiter

import (
	"testing"
)

//  / W1 count pin : the claimable view's
// host-lock scan (hostLockHolder, run once per view inside the hold)
// re-read the per-card holder rows (holdersOnCard) the view's own report
// loop had just read in the SAME hold, one per MANAGED card. The view writes
// no lease row, so a re-read of the same moment returns the same rows — it
// was work the view already paid. With two managed cards (the fixture's
// arbiter governs fixtureCard and secondCard) and two registry cards with
// bounds (fixtureCard and thirdCard), one ClaimableAll paid FOUR holder-row
// scans for two facts: the view's two reads plus the scan's two re-reads.
// The scan now takes each card's rows from the view's own reads
// (cardHolderRows), asking the store only for a card the view did not cover
// (secondCard — managed but not a registry card) or left unreadable.
//
// The store counts holder-row scans in holdersOnCardReads; this pin drives
// ONE ClaimableAll with a live excluded holder on the fixture card:
//
//   - AFTER: 3 — the view's two registry-card reads (fixtureCard,
//     thirdCard) + the scan's one fallback read (secondCard, uncovered).
//   - BEFORE: 4 — those two reads PLUS the scan's two re-reads (fixtureCard,
//     secondCard).
//
// Count-based (not allocation or time based), so it holds under -race as
// well. The answer is unchanged: the scan still names the live excluded
// holder (HeldBy) from the view's own rows. It fails on the old code, where
// the scan re-read every managed card (4 scans, not 3).
func TestClaimableAllReusesItsOwnHolderRows(t *testing.T) {
	t.Parallel()
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	// A live excluded holder on the fixture card: the scan's answer is
	// observable (HeldBy) and must come from the view's own rows.
	seedExcludedOwnerRow(t, a, clk, "excluded-runtime-owner", "excluded-runtime-125b", 1000, 999)
	base := a.store.holdersOnCardReads.Load()

	all := a.ClaimableAll()
	rep, ok := all[fixtureCard]
	if !ok || !rep.Reported {
		t.Fatalf("ClaimableAll has no reported entry for the fixture card: %+v", all)
	}
	// The answer is unchanged: the host lock is held by the live excluded
	// lease, named by the scan served from the view's rows.
	if !rep.HostRAM.Held || rep.HostRAM.HeldBy != "excluded-runtime-owner" {
		t.Fatalf("host lock = held=%v held_by=%q, want held by excluded-runtime-owner (the scan must still see the view's rows)", rep.HostRAM.Held, rep.HostRAM.HeldBy)
	}
	// The scans: the view's two registry-card reads (fixtureCard, thirdCard)
	// plus the scan's ONE fallback read (secondCard — managed but not a
	// registry card, so the view did not read it). The old scan re-read both
	// managed cards, for a fourth scan.
	if got := a.store.holdersOnCardReads.Load() - base; got != 3 {
		t.Fatalf("one ClaimableAll made %d holder-row scans, want 3 (the view's 2 registry-card reads + the scan's 1 uncovered-card read; the old code re-read the scan's 2 managed cards and made 4)", got)
	}
}
