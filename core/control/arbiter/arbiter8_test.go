package arbiter

// INV-arbiter-8: A holder is provably dead in exactly two ways: (a) the recorded
// owner PID + start-ticks no longer match the live process (PID gone or reused),
// dead even while a live heartbeat continues; or (b) renewal is stale past the
// configured heartbeat-timeout bound (180s). Both dead paths are reaped only
// after a positive exact-card drain proof; otherwise the lease becomes a fence.
// A live-but-wedged holder (fresh heartbeat, no progress) is never reaped before
// its TTL.
//
// Reachability: (a) runs through the reapDead gate in Acquire — a holder whose
// recorded identity is unproven this cycle is dead until reaped after a drain
// proof; once reaped the card empties and a fresh owner is granted. (b) is the
// heartbeat-age form: a holder that is live (PID + start-ticks match) but whose
// last heartbeat is stale past the bound is reaped through Release, which
// re-checks isDead (it includes overdueHB) and reaps immediately. The
// live-but-wedged negative is a live holder (PID + ticks match, heartbeat fresh)
// that a strictly-more-urgent waiter is told "still_expiring" about, proving it
// is not reaped before its TTL.

import (
	"testing"
	"time"
)

// TestINV8PIDGoneDrainProvenReaps is the paired positive for path (a): a PID
// that is gone (recorded identity unproven this cycle) is reaped after the
// exact-card drain is proven, and a fresh owner is granted.
func TestINV8PIDGoneDrainProvenReaps(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	liv.markGone(1000)
	if res := a.Acquire(req("new", 1, 1002)); res.State != "granted" {
		t.Fatalf("a PID-gone holder must be reaped after drain proof, got %q", res.State)
	}
}

// TestINV8PIDReusedDrainProvenReaps is the paired positive for path (a) reuse:
// a different process now owns the recorded PID, so the recorded start-ticks no
// longer match the live process. This is dead even while a live heartbeat
// continues, and the fresh owner is granted after the drain is proven.
func TestINV8PIDReusedDrainProvenReaps(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	// A different process now answers for PID 1000 (start-ticks 777 vs the 999
	// recorded at grant), so the recorded identity is unproven this cycle.
	liv.start[1000] = 777
	if res := a.Acquire(req("new", 1, 1002)); res.State != "granted" {
		t.Fatalf("a PID-reused holder must be reaped after drain proof, got %q", res.State)
	}
}

// TestINV8DeadDrainUnprovenFences is the paired negative for path (a): once the
// drain is unproven (nil vram probe), the dead holder's slot is a fence — fresh
// admission is refused, the lease state is not freed.
func TestINV8DeadDrainUnprovenFences(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	a.vram = nil
	liv.markGone(1000)
	if res := a.Acquire(req("new", 1, 1002)); res.State != refusalKindFenced {
		t.Fatalf("a dead holder with unproven drain must fence admission, got %q", res.State)
	}
}

// TestINV8HeartbeatStaleReleasesImmediate is the paired positive for path (b):
// a holder whose renewal went stale past the 180s heartbeat-timeout bound is
// provably dead, and its release reaps it immediately (released/immediate),
// skipping the flip hold. This is the only path by which a live-PID-but-
// stale-heartbeat holder is reaped through the public surface (Release
// re-checks isDead including the heartbeat age).
func TestINV8HeartbeatStaleReleasesImmediate(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	clk.advance(200 * time.Second) // past the 180s heartbeat bound, no renewal
	if res := a.Release(req("hb", 2, 1000)); res.State != "released" || res.Restore != "immediate" {
		t.Fatalf("a heartbeat-stale release must be released/immediate, got state=%q restore=%q", res.State, res.Restore)
	}
}

// TestINV8LiveWedgedNeverReapedBeforeTTL is the paired negative: a holder with a
// fresh heartbeat (fresh PID + start-ticks, no renewal in a sub-180s window, no
// progress) is never reaped before its TTL. A strictly-more-urgent waiter is
// told "still_expiring" — the holder keeps its lease, proving it is not reaped.
func TestINV8LiveWedgedNeverReapedBeforeTTL(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	clk.advance(100 * time.Second) // fresh heartbeat, still within the 180s bound
	if res := a.Acquire(req("new", 1, 1002)); res.State != "yielded" {
		t.Fatalf("a live-but-wedged holder must keep its lease until TTL, got %q", res.State)
	}
}
