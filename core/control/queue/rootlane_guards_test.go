package queue

// rootlane_guards_test.go — the P0 root lane's never-due / never-age guards in
// the orderer (INV-queue-3 as amended 2026-12-14, operator 2026-12-14). The
// dispatch-order head pin (tests/contracts/queue/rootlane_test.go) ranks the
// P0 job first, but the guards are a separate law: P0 is NEVER due (a zero band
// window would make every P0 "due" by arithmetic) and P0 NEVER ages (its band
// is already the strongest — "never ages into 0 or 1"). These pins fail if the
// guards in ordering.go's dueLocked/ageOnLocked are removed.

import (
	"testing"
	"time"
)

// stubBandWait6 is the six-band window table the registry's bandWaitSource
// now carries (key "0" optional, default 0 = never due). Band 0 reads 0.
type stubBandWait6 [6]int

// BandWaitSecs implements bandWaitSource.
func (w stubBandWait6) BandWaitSecs(band int) int {
	if band < 0 || band > 5 {
		return 0
	}
	return w[band]
}

// TestRootLaneP0NeverDueIsTheGuard pin: a P0 job whose wait exceeds any window
// is NEVER due (the guard in dueLocked). REVERT-PROOF: without the
// `if j.Priority == 0 { return false }` guard, the zero window makes every P0
// due by arithmetic (now-ws >= 0 is always true once queued). Mutation: remove
// the P0 guard in dueLocked.
func TestRootLaneP0NeverDueIsTheGuard(t *testing.T) {
	t.Parallel()
	o := &priorityOrderer{bw: stubBandWait6{0, 300, 900, 1800, 3600, 7200}}
	const t0 = 1_730_000_000.0
	p0 := Job{JobID: "p0", Priority: 0, QueuedAt: t0}
	// Far past every band's window: a P3 would be due; P0 must never be.
	now := t0 + 86400
	if o.due(p0, "entry-a", now) {
		t.Fatal("the P0 job is due — P0 is NEVER due (the guard in dueLocked must hold)")
	}
	// The control: the same clock, a P3 job IS due (the guard is P0-specific).
	p3 := Job{JobID: "p3", Priority: 3, QueuedAt: t0}
	if !o.due(p3, "entry-a", now) {
		t.Fatal("the P3 job is not due past W(3) — the pin's control is broken")
	}
}

// TestRootLaneP0NeverAgesIsTheGuard pin: a P0 job's aged band is ALWAYS 0, no
// matter how long it has waited (the guard in ageOnLocked). REVERT-PROOF:
// without the `if j.Priority == 0 { return 0 }` guard, a due P0 would age
// (max(2, 0-1) = 2) and the root lane would lose its band. Mutation: remove the
// P0 guard in ageOnLocked.
func TestRootLaneP0NeverAgesIsTheGuard(t *testing.T) {
	t.Parallel()
	o := &priorityOrderer{bw: stubBandWait6{0, 300, 900, 1800, 3600, 7200}}
	const t0 = 1_730_000_000.0
	p0 := Job{JobID: "p0", Priority: 0, QueuedAt: t0}
	// Far past every window: the aged band is still 0.
	if got := o.ageOn(p0, "entry-a", t0+86400); got != 0 {
		t.Fatalf("aged P0 = %d, want 0 (P0 NEVER ages; the guard in ageOnLocked must hold)", got)
	}
	// The control: a P3 past W(3) ages to 2 (the pin's control is live).
	p3 := Job{JobID: "p3", Priority: 3, QueuedAt: t0}
	if got := o.ageOn(p3, "entry-a", t0+86400); got != 2 {
		t.Fatalf("aged P3 = %d, want 2 (the aging control is broken)", got)
	}
}

// keep the time import if the pins above are trimmed.
var _ = time.Second
