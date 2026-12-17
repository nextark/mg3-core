package arbiter

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// All owners remain alive throughout these tests. In particular, Release must
// retain a released row rather than take the dead-holder reap shortcut.
func liveBatchReleaseFixture(t *testing.T, interactive, more bool) (*Arbiter, *fakeClock, Request) {
	t.Helper()
	a, clk, _, _, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return interactive })
	r := req("live-batch", 3, 1000)
	r.Batch = BatchHint{ID: "live-batch", More: more}
	if got := a.Acquire(r); got.State != "granted" {
		t.Fatalf("acquire: %+v", got)
	}
	clk.advance(time.Second)
	return a, clk, r
}

func assertLiveReleasedRow(t *testing.T, a *Arbiter, clk *fakeClock, r Request) *holder {
	t.Helper()
	row, ok, err := a.store.ownerState(r.Owner)
	if err != nil || !ok || !row.released {
		t.Fatalf("live release must retain released row: ok=%v err=%v row=%+v", ok, err, row)
	}
	h := holderFromRow(row, r.Card, a.liveness, a.hostram, clk.now())
	bounds, _ := a.reg.CardArbiterBounds(r.Card)
	if h.isDead(a.checkerFor(r.Card), clk.now(), bounds.HeartbeatTimeout) {
		t.Fatal("fixture took dead-holder path")
	}
	return h
}

func TestBatchLiveReleaseSkipsFlipHoldDefer(t *testing.T) {
	t.Parallel()
	for _, interactive := range []bool{false, true} {
		name := "batch"
		if interactive {
			name = "interactive guard"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, clk, r := liveBatchReleaseFixture(t, interactive, false)
			got := a.Release(r)
			assertLiveReleasedRow(t, a, clk, r)
			want := "immediate"
			if interactive {
				want = "deferred"
			}
			if got.State != "released" || got.Restore != want {
				t.Fatalf("release inside flip hold: %+v, want %s", got, want)
			}
			if !interactive && (!isRestore(got.Grant) || got.Rule != "release=batch_done") {
				t.Fatalf("batch must restore now: %+v", got)
			}
		})
	}
}

func TestBatchLiveReleaseSkipsRestoreGrace(t *testing.T) {
	t.Parallel()
	a, clk, r := liveBatchReleaseFixture(t, false, false)
	if got := a.Release(r); got.State != "released" {
		t.Fatalf("release: %+v", got)
	}
	assertLiveReleasedRow(t, a, clk, r)
	// Model the execution plane's drain of the released row and an owed restore.
	// The grace is freshly anchored; only the real release's leaver mark skips it.
	if err := a.store.delete(r.Owner); err != nil {
		t.Fatal(err)
	}
	a.disarmResident(r.Card)
	a.notePendingRestore(r.Card, r.Owner, clk.now().Add(-time.Second))
	if got := a.takePendingRestore(); !isRestore(got) {
		t.Fatalf("batch restore waited inside fresh grace: %+v", got)
	}
}

// Release leaves a restore-debt row, not an unreleased park. Seed the standing
// park shape explicitly to exercise decision.go's yield-now branch with the
// identity mark produced by a real live Release; this is a branch test, not a
// claim that Release itself reopens a standing lease.
func releasedBatchPark(t *testing.T, sameHolder bool) (*Arbiter, Request) {
	t.Helper()
	a, clk, r := liveBatchReleaseFixture(t, false, false)
	if got := a.Release(r); got.State != "released" {
		t.Fatalf("release: %+v", got)
	}
	h := assertLiveReleasedRow(t, a, clk, r)
	if err := a.store.delete(r.Owner); err != nil {
		t.Fatal(err)
	}
	h.released = false
	h.flipHoldUntil = time.Time{}
	h.jobID = ""
	if !sameHolder {
		h.id = "other-park"
	}
	if err := a.store.insert(h, r.Card); err != nil {
		t.Fatal(err)
	}
	ext := req("waiting-render", 3, 1001)
	ext.Unit = ""
	return a, ext
}

func TestBatchLiveReleaseYieldsRecordedParkNow(t *testing.T) {
	t.Parallel()
	a, ext := releasedBatchPark(t, true)
	got := a.Acquire(ext)
	if got.State != "yielded" || got.YieldReason != yieldReasonIdleFlip || got.Rule != "release=batch_done" {
		t.Fatalf("recorded holder must yield before idle window: %+v", got)
	}
	row, ok, err := a.store.ownerState("live-batch")
	if err != nil || !ok || !row.yielded {
		t.Fatalf("yield must reach recorded holder: ok=%v err=%v row=%+v", ok, err, row)
	}
}

func TestBatchLeaverMarkOnlyYieldsRecordedHolder(t *testing.T) {
	t.Parallel()
	a, ext := releasedBatchPark(t, false)
	got := a.Acquire(ext)
	if got.State == "yielded" || got.State == "granted" {
		t.Fatalf("another holder inherited leaver's immediate yield: %+v", got)
	}
	row, ok, err := a.store.ownerState("other-park")
	if err != nil || !ok || row.yielded {
		t.Fatalf("unrelated park must keep idle window: ok=%v err=%v row=%+v", ok, err, row)
	}
}

func TestBatchLiveMoreGapKeepsModelResident(t *testing.T) {
	t.Parallel()
	a, clk, r := liveBatchReleaseFixture(t, false, true)
	// A real swapped-in holder owes a restore of the model it displaced.
	// Keep the grant's more hint, and give its row the normal flip debt.
	seedFlipAnchorHolder(t, a, clk, r.Owner, time.Second)
	got := a.Release(r)
	if got.State != "released" || got.Restore != "deferred" || isRestore(got.Grant) {
		t.Fatalf("more release must keep loaded model: %+v", got)
	}
	h := assertLiveReleasedRow(t, a, clk, r)
	// A sweep has no waiter to stop a speculative restore. The persisted debt
	// must therefore cover the whole gap, beyond the ordinary flip-hold window.
	gap := a.cardBatchGap(r.Card)
	if want := clk.now().Add(gap); !h.flipHoldUntil.Equal(want) {
		t.Errorf("persisted gap deadline = %s, want %s", h.flipHoldUntil, want)
	}
	clk.advance(time.Duration(a.cardFlipHold(r.Card))*time.Second + time.Second)
	if gs := a.ReapSweep(); len(gs) != 0 {
		t.Errorf("first sweep restored during batch gap: %+v", gs)
	}
	clk.advance(a.cardRestoreGrace(r.Card) + time.Second)
	if gs := a.ReapSweep(); len(gs) != 0 {
		t.Errorf("sweep restored during batch gap after ordinary grace: %+v", gs)
	}
	// Report the current loaded model so an external waiter engages the flip gate. Poll
	// twice: its standing claim creates demand pressure on the second cycle.
	a.SetResidencyReporter(func(string) bool { return true })
	a.SetLoadedRuntimeReporter(func(string) string { return r.Unit })
	weak := req("weak-gap", 5, 1002)
	weak.Unit = ""
	for i := 0; i < 2; i++ {
		res := a.Acquire(weak)
		if res.Grant != nil || res.Rule != "release=batch_gap" {
			t.Errorf("weak poll %d moved model during gap: %+v", i, res)
		}
		clk.advance(time.Second)
	}
	// Cancelling the weaker waiter removes demand pressure. Its earlier polls
	// may have exposed the restore debt, but that must not end the live gap.
	if res := a.Release(weak); res.State != "released" {
		t.Fatalf("cancel waiter: %+v", res)
	}
	clk.advance(a.cardRestoreGrace(r.Card) + time.Second)
	if gs := a.ReapSweep(); len(gs) != 0 {
		t.Errorf("waiter cancellation restored during live batch gap: %+v", gs)
	}
	clk.advance(gap)
	if res := a.Acquire(weak); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("weaker flip must ship after gap: %+v", res)
	}
}

func TestBatchModelSwitchClearsStaleMore(t *testing.T) {
	t.Parallel()
	a, clk, r := liveBatchReleaseFixture(t, false, true)
	if got := a.Release(r); got.State != "released" {
		t.Fatalf("release: %+v", got)
	}
	assertLiveReleasedRow(t, a, clk, r)
	lane := a.laneUnit(r.Card, r.Unit)
	if _, ok := a.batchMore[r.Card][lane]; !ok {
		t.Fatal("release did not arm old model's gap")
	}
	// A stronger external borrower takes the card after the old model drains.
	// The released row may already be reaped, so applyGrant can have no winner.
	a.disarmResident(r.Card)
	next := req("new-model", 1, 1001)
	next.Unit = ""
	got := a.Acquire(next)
	if got.State != "granted" {
		t.Fatalf("stronger model switch: %+v", got)
	}
	if _, stale := a.batchMore[r.Card][lane]; stale {
		t.Error("different-model grant retained old model's batchMore")
	}
	if rem := a.batchMoreHold(r.Card, 5, clk.now()); rem != 0 {
		t.Errorf("dead model still holds weaker work for %s", rem)
	}
}
