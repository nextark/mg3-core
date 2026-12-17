package arbiter

// D2 (lane-a audit, 2026-11-01 — the flip-anchor column swap): the flip anchor
// (flipAnchorTS) is INV-arbiter-5's inherited flip anchor and the release-side
// restore-or-defer fallback ("flip_ts or acquired_ts"). store.insert wrote it
// into the flip_anchor_id column and "" into flip_anchor_ts, so the anchor was
// destroyed at every store round-trip: a renewing holder's release always fell
// back to its renewal-stamped start and the restore always deferred, and the
// owed restore debt (notePendingRestore's non-zero-anchor gate) was silently
// dropped at reap. These tests pin (1) the round-trip on a FRESH store and on a
// MIGRATED store — fresh and migrated must behave alike — including the upsert
// every renewal performs, and (2) the behavioral cascade: a fresh flip defers
// the release-side restore, a flip older than flip_hold_secs restores
// immediately, through a renew and across an arbiter reopen. POS+NEG pairs:
// the anchor survives (POS), is preserved by re-insert (POS), and a zero anchor
// round-trips as zero — never invented (NEG).

import (
	"path/filepath"
	"testing"
	"time"
)

// assertFlipAnchorRoundTrip runs the round-trip assertions against one store:
// insert a holder carrying a non-zero flip anchor, read it back, re-insert it
// (the upsert shape every renewal performs) and read it back again, then zero
// the anchor and prove nothing re-invents it.
func assertFlipAnchorRoundTrip(t *testing.T, st *store) {
	t.Helper()
	now := time.Unix(1_730_000_000, 0).UTC()
	anchor := now.Add(-30 * time.Second)
	h := &holder{
		id: "anchor-owner", role: "model-coding", priority: 2,
		card: fixtureCard, phase: LeasePhaseActive, jobID: "job-anchor-owner",
		start: now, expiry: now.Add(900 * time.Second), lastHB: now,
		createdAt: now.Add(-2 * time.Minute), updatedAt: now,
		flipAnchorTS:  anchor,
		flipHoldUntil: anchor.Add(60 * time.Second),
		claimedPID:    1000, claimedStartTicks: 999,
	}
	if err := st.insert(h, fixtureCard); err != nil {
		t.Fatalf("insert: %v", err)
	}
	row, ok, err := st.ownerState("anchor-owner")
	if err != nil || !ok {
		t.Fatalf("ownerState after insert: ok=%v err=%v", ok, err)
	}
	if !row.flipAnchorTS.Equal(anchor) {
		t.Fatalf("flip anchor lost at insert round-trip: got %s want %s", row.flipAnchorTS, anchor)
	}

	// The upsert path (every renewal re-inserts its row) must preserve the
	// anchor — this is the exact write that used to destroy it.
	h2 := holderFromRow(row, fixtureCard, newFakeLiveness(), newFakeHostram(), now)
	h2.lastHB = now.Add(time.Second)
	if err := st.insert(h2, fixtureCard); err != nil {
		t.Fatalf("re-insert: %v", err)
	}
	row2, ok, err := st.ownerState("anchor-owner")
	if err != nil || !ok {
		t.Fatalf("ownerState after re-insert: ok=%v err=%v", ok, err)
	}
	if !row2.flipAnchorTS.Equal(anchor) {
		t.Fatalf("flip anchor lost at upsert round-trip: got %s want %s", row2.flipAnchorTS, anchor)
	}

	// NEG: a zero anchor round-trips as zero — the store never invents one.
	h3 := holderFromRow(row2, fixtureCard, newFakeLiveness(), newFakeHostram(), now)
	h3.flipAnchorTS = time.Time{}
	if err := st.insert(h3, fixtureCard); err != nil {
		t.Fatalf("zero-anchor re-insert: %v", err)
	}
	row3, ok, err := st.ownerState("anchor-owner")
	if err != nil || !ok {
		t.Fatalf("ownerState after zero-anchor re-insert: ok=%v err=%v", ok, err)
	}
	if !row3.flipAnchorTS.IsZero() {
		t.Fatalf("a zero flip anchor must never be invented, got %s", row3.flipAnchorTS)
	}
}

// TestFlipAnchorSurvivesStoreRoundTrip pins the anchor round-trip (INV-arbiter-5
// anchor inheritance) on a fresh store and on a migrated store alike.
func TestFlipAnchorSurvivesStoreRoundTrip(t *testing.T) {
	t.Run("fresh store", func(t *testing.T) {
		t.Parallel()
		st, err := newStore(filepath.Join(t.TempDir(), "arb.sqlite"))
		if err != nil {
			t.Fatalf("newStore: %v", err)
		}
		defer st.close()
		assertFlipAnchorRoundTrip(t, st)
	})
	t.Run("migrated store", func(t *testing.T) {
		t.Parallel()
		// A pre-existing v3 store (no released column, refusal stamps present)
		// migrates forward; the anchor round-trip must behave exactly like the
		// fresh store's.
		path := filepath.Join(t.TempDir(), "arb.sqlite")
		seedLegacyStore(t, path, 3)
		st, err := newStore(path)
		if err != nil {
			t.Fatalf("newStore over legacy store: %v", err)
		}
		defer st.close()
		assertFlipAnchorRoundTrip(t, st)
	})
}

// seedFlipAnchorHolder plants a LIVE holder whose flip anchor is flipAge old
// while its start/heartbeat are fresh — the renewing holder whose anchor must
// outlive its renewals (the release decision must run from the ORIGINAL flip
// instant, never the last renewal).
func seedFlipAnchorHolder(t *testing.T, a *Arbiter, clk *fakeClock, owner string, flipAge time.Duration) time.Time {
	t.Helper()
	now := clk.now()
	anchor := now.Add(-flipAge)
	h := &holder{
		id: owner, role: "model-coding", priority: 2,
		card: fixtureCard, phase: LeasePhaseActive, jobID: "job-" + owner,
		start: now, expiry: now.Add(900 * time.Second), lastHB: now,
		createdAt: anchor, updatedAt: now,
		flipAnchorTS:  anchor,
		flipHoldUntil: anchor.Add(time.Duration(60) * time.Second), // regdir flip_hold_secs
		claimedPID:    1000, claimedStartTicks: 999,
		livePID: 1000, liveStartTicks: 999,
	}
	if err := a.store.insert(h, fixtureCard); err != nil {
		t.Fatalf("seed flip holder: %v", err)
	}
	return anchor
}

// TestFlipAnchorDrivesReleaseRestoreDecision pins the D2 behavioral cascade:
// the release-side restore-or-defer decision runs from the ORIGINAL flip
// instant. A flip inside flip_hold_secs defers (POS baseline); a flip older
// than the hold restores immediately even though the holder renewed since
// (POS — FAILS while the anchor is lost at any round-trip); the same holds
// across an arbiter reopen (NEG against persistence regressions).
func TestFlipAnchorDrivesReleaseRestoreDecision(t *testing.T) {
	t.Run("fresh flip defers", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		anchor := seedFlipAnchorHolder(t, a, clk, "h", 10*time.Second)
		if res := a.Renew(req("h", 2, 1000)); res.State != "renewed" {
			t.Fatalf("renew = %q, want renewed", res.State)
		}
		res := a.Release(req("h", 2, 1000))
		if res.State != "released" || res.Restore != "deferred" {
			t.Fatalf("a fresh flip must defer the release-side restore, got state=%q restore=%q", res.State, res.Restore)
		}
		// The released row is the durable debt and keeps the ORIGINAL anchor.
		row, ok, err := a.store.ownerState("h")
		if err != nil || !ok || !row.released {
			t.Fatalf("the deferred restore's debt row must persist released, ok=%v err=%v row=%+v", ok, err, row)
		}
		if !row.flipAnchorTS.Equal(anchor) {
			t.Fatalf("the debt row must keep the original flip anchor: got %s want %s", row.flipAnchorTS, anchor)
		}
	})
	t.Run("elapsed flip restores immediately", func(t *testing.T) {
		t.Parallel()
		a, clk, _, _, _ := newArb(t, false)
		seedFlipAnchorHolder(t, a, clk, "h", 120*time.Second) // older than the 60s hold
		if res := a.Renew(req("h", 2, 1000)); res.State != "renewed" {
			t.Fatalf("renew = %q, want renewed", res.State)
		}
		res := a.Release(req("h", 2, 1000))
		if res.State != "released" || res.Restore != "immediate" {
			t.Fatalf("a flip older than flip_hold_secs must restore immediately despite fresh renewals, got state=%q restore=%q", res.State, res.Restore)
		}
	})
	t.Run("elapsed flip across renew and reopen", func(t *testing.T) {
		t.Parallel()
		path := t.TempDir()
		a, clk := fileArb(t, path)
		seedFlipAnchorHolder(t, a, clk, "h", 120*time.Second)
		if res := a.Renew(req("h", 2, 1000)); res.State != "renewed" {
			t.Fatalf("renew = %q, want renewed", res.State)
		}
		// Simulated restart: a fresh arbiter over the same store (the reopen
		// pattern arbiter11_test.go established).
		a2, _ := fileArb(t, path)
		res := a2.Release(req("h", 2, 1000))
		if res.State != "released" || res.Restore != "immediate" {
			t.Fatalf("the anchor must survive the reopen: a flip older than the hold restores immediately, got state=%q restore=%q", res.State, res.Restore)
		}
	})
}
