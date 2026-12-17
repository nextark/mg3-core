package gateway

import "testing"

// TestStreamListenerRunsOneLanePerChainEntry: the dispatch lane count follows
// the registry (INV-queue-15, one lane per chain entry), never a literal. The
// clear fixture declares one card and one remote slot.
func TestStreamListenerRunsOneLanePerChainEntry(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	if want := len(f.reg.Cards()) + len(f.reg.Slots()); want != 2 || f.sl.lanes != want {
		t.Fatalf("lanes = %d, want %d (one per card and slot of the fixture's 1 card + 1 slot)", f.sl.lanes, want)
	}
}
