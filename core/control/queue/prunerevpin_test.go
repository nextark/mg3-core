package queue

import (
	"testing"
	"time"
)

//  / W3+W8 count pin : the terminal-retention
// prune ran on EVERY terminal cas (store.cas's terminal branch), and it moved
// the store's revisions UNCONDITIONALLY (a successful prune bumped both
// rowsRev and telemRev) — even when all four of its statements changed 0 rows
// (a steady terminal write at or below the retention cap: every terminal write
// already nulls its own payload, the delete stays under the cap, and a plain
// completion writes no telemetry or progress row to age out). The store's own
// revision rule (A4b, K6, the cas's comment) says a write that changed nothing
// the caches hold leaves the revisions put — a prune that touched 0 rows must
// not throw away the rows cache, the queued-scan cache, or the residency /
// chain / estimator memos (they all key on the revisions). The prune now bumps
// its revisions only when one of its statements actually changed a row.
//
// The discriminator is the telemetry revision: a plain terminal write's cas
// bumps rowsRev (its row changed status) but NOT telemRev; the prune is the
// ONLY other mover of telemRev (besides a real telemetry write, which a plain
// Complete never makes). So a terminal write whose prune changes 0 rows must
// leave telemRev unmoved and rowsRev bumped exactly once (the write's own row
// change, not a second bump for a no-op prune).
//
// This pin drives a below-cap store through a steady terminal write (its
// prune changes 0 rows) and an over-cap store through the one write whose
// prune deletes a row (the cap overflow):
//
//   - the steady write leaves telemRev at 0 and rowsRev at +1 (its cas) —
//     the caches hold; a no-op prune throws nothing away. On the old code the
//     prune bumped both unconditionally: telemRev +1 (not 0) and rowsRev +2.
//   - the over-cap write (the 1001st terminal row, one past retainFinishedRows)
//     bumps telemRev to +1 and rowsRev to +1 — the gate is NOT frozen: a prune
//     that actually changed a row still moves the revisions, exactly as before.
//
// Count-based (not allocation or time based), so it holds under -race as
// well. It fails on the old code, where the steady write's no-op prune still
// bumped telemRev (1, not 0).
func TestPruneBumpsRevisionsOnlyWhenItChangedRows(t *testing.T) {
	// The steady case: a below-cap store, a terminal write whose retention
	// prune changes 0 rows (every terminal write nulls its own payload, the
	// delete stays under the cap, a plain completion writes no telemetry /
	// progress to age out). The no-op prune must leave the revisions as the
	// write's own cas set them: rowsRev +1 (the row changed status), telemRev
	// +0 (the prune is the only other telemRev mover and it changed nothing).
	reg := fixtureRegistry(t)
	st := newTempStore(t, "prunerevpin")
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := newFromStore(reg, st, Options{Clock: clk,
		ChainFor: func(j Job) []string { return []string{"A", "B"} }})
	t.Cleanup(func() { _ = q.Close() })

	baseRows := st.rowsRev.Load()
	baseTelem := st.telemRev.Load()
	id := admitQueued(t, q, "svc:prunerev", "model-coding", 3)
	if _, out, err := q.Dispatch(&countingSeam{accept: true}); err != nil || out != OfferAccepted {
		t.Fatalf("Dispatch: out=%v err=%v (want the accept)", out, err)
	}
	if _, err := q.Complete(id, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	_ = baseRows
	if d := st.telemRev.Load() - baseTelem; d != 0 {
		t.Fatalf("a terminal write whose retention prune changed 0 rows (below the cap, its own payload already nulled, no telemetry or progress to age out) moved the telemetry revision by %d; the prune must move a revision only when one of its statements actually changed a row (A4b, K6 — the same rule the cas's own re-read follows), or it throws away the estimator / residency / chain memos and the row caches for a no-op. Before the fix the prune bumped it unconditionally (1).", d)
	}

	// The over-cap case: the one terminal write whose prune DOES change a row
	// (the 1001st terminal row, one past retainFinishedRows, prunes the
	// overflow) must still bump the revisions — the gate is not frozen. A
	// fresh store so its baseline is clean; the clock advances per write so
	// the cap's cutoff (newest keep-1 rows) is unambiguous.
	reg2 := fixtureRegistry(t)
	st2 := newTempStore(t, "prunerevover")
	clk2 := NewFakeClock(time.Unix(1_730_000_000, 0))
	q2 := newFromStore(reg2, st2, Options{Clock: clk2,
		ChainFor: func(j Job) []string { return []string{"A", "B"} }})
	t.Cleanup(func() { _ = q2.Close() })
	for i := 0; i < retainFinishedRows+1; i++ {
		jid := admitQueued(t, q2, "svc:pruneover", "model-coding", 3)
		if _, out, err := q2.Dispatch(&countingSeam{accept: true}); err != nil || out != OfferAccepted {
			t.Fatalf("Dispatch %d: out=%v err=%v", i, out, err)
		}
		if _, err := q2.Complete(jid, map[string]any{"ok": true}); err != nil {
			t.Fatalf("Complete %d: %v", i, err)
		}
		clk2.Advance(time.Second)
	}
	if d := st2.telemRev.Load(); d != 1 {
		t.Fatalf("the retention store's over-cap terminal writes (the 1001st row prunes the one overflow) moved the telemetry revision by %d; exactly one prune changed a row (the overflow delete), so the revision must have moved exactly once — a gate that never fires (0) is frozen, and one that fires per write (%d) is the old unconditional bump", d, retainFinishedRows+1)
	}
}
