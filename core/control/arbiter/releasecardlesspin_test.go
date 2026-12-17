package arbiter

import (
	"testing"
)

//  / W1 count pin : the card-less release (the
// wire's common shape — shared/spec/lease.json's ReleaseRequest addresses a
// lease by its identity alone, no card) read the requester's owner row TWICE in
// one decision: once to resolve the card from the row (INV-arbiter-10) and
// again at the release decision's head. No owner-row write happens between the
// two uses (only the claim withdrawal), so the two reads are identical and the
// second is pure re-read. The fix reads the row once at the decision's head and
// uses it for both the card resolution and the decision.
//
// The store counts owner-row point reads in ownerStateReads. This pin drives
// ONE card-less Release of a live holder and counts the owner-row reads the
// decision makes:
//
//   - AFTER: 1 — the row read once, for both the card resolution and the
//     decision.
//   - BEFORE: 2 — the card-resolution read plus the decision's re-read after
//     the withdrawal.
//
// Count-based (not allocation or time based), so it holds under -race as well.
// It fails on the old code, where the card-less path re-read the row after the
// withdrawal. The release answer itself is unchanged (released/deferred).
func TestCardlessReleaseReadsOwnerRowOnce(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	// A live holder on the fixture card (the row the card-less release resolves).
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("seed acquire: granted, got %q", res.State)
	}
	base := a.store.ownerStateReads.Load()

	// The wire's card-less release: the card is the lease's own recorded card.
	res := a.Release(Request{Owner: "holder"})
	if res.State != "released" {
		t.Fatalf("card-less release: released, got %q", res.State)
	}
	got := a.store.ownerStateReads.Load() - base
	t.Logf("card-less release owner-row reads = %d", got)
	if got != 1 {
		t.Fatalf("one card-less release made %d owner-row reads, want 1 (the row read once for the card resolution + decision; the old code re-read it after the withdrawal, making 2)", got)
	}
}
