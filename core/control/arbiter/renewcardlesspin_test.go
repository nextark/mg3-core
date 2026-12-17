package arbiter

import (
	"testing"
)

//  / W1 count pin : the card-less renewal (the
// wire's common shape — shared/spec/lease.json's RenewRequest addresses the
// lease by its identity alone, no card) read the requester's owner row TWICE in
// one decision: once to resolve the card from the row (INV-arbiter-10) and
// again at the renewal decision's head. No owner-row write or reap happens
// between the two uses (only the registry bounds lookup and the phase check),
// so the two reads are identical and the second is pure re-read. The fix reads
// the row once at the decision's head and uses it for both the card resolution
// and the decision.
//
// The store counts owner-row point reads in ownerStateReads. This pin drives
// ONE card-less heartbeat Renew (no job id, so the G2 activity read is skipped)
// of a live holder and counts the owner-row reads the decision makes:
//
//   - AFTER: 1 — the row read once, for both the card resolution and the
//     decision.
//   - BEFORE: 2 — the card-resolution read plus the decision's re-read.
//
// Count-based (not allocation or time based), so it holds under -race as well.
// It fails on the old code, where the card-less path re-read the row at the
// decision's head. The renewal answer itself is unchanged (renewed).
func TestCardlessRenewReadsOwnerRowOnce(t *testing.T) {
	t.Parallel()

	a, _, _, _, _ := newArb(t, false)
	// A live holder on the fixture card (the row the card-less renewal resolves).
	if res := a.Acquire(req("holder", 2, 1000)); res.State != "granted" {
		t.Fatalf("seed acquire: granted, got %q", res.State)
	}
	base := a.store.ownerStateReads.Load()

	// The wire's card-less heartbeat renewal: no card (resolved from the row),
	// no job id (the G2 activity read is skipped), the active phase.
	res := a.Renew(Request{
		Owner:      "holder",
		Unit:       "model-coding",
		Priority:   2,
		TTLSeconds: 900,
		OwnerPID:   1000,
		LeasePhase: LeasePhaseActive,
	})
	if res.State != "renewed" {
		t.Fatalf("card-less renewal: renewed, got %q", res.State)
	}
	got := a.store.ownerStateReads.Load() - base
	t.Logf("card-less renewal owner-row reads = %d", got)
	if got != 1 {
		t.Fatalf("one card-less renewal made %d owner-row reads, want 1 (the row read once for the card resolution + decision; the old code re-read it at the decision's head, making 2)", got)
	}
}
