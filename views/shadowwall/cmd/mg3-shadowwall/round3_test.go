package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fulfillmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/webmon"
)

// TestSeenStoreLifecycle: NEW badges last until seen or aged; the seen
// file persists across restarts; writes are debounced (sparing).
func TestSeenStoreLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen.json")
	s := OpenSeen(path)
	now := time.Unix(1_800_000_000, 0)
	if !s.IsNew("SITE-A-1", 60*time.Second, now) {
		t.Fatal("fresh unseen ref must be NEW")
	}
	if s.IsNew("SITE-A-old", 2*time.Hour, now) {
		t.Fatal("aged ref must not be NEW")
	}
	// Seen after the display window; persists to disk.
	s.Observe("SITE-A-1", 60*time.Second, 31*time.Second, now)
	if s.IsNew("SITE-A-1", 60*time.Second, now) {
		t.Fatal("seen ref must drop the NEW badge")
	}
	s.Save()
	s2 := OpenSeen(path)
	if s2.IsNew("SITE-A-1", 60*time.Second, now) {
		t.Fatal("seen state must persist across restarts")
	}
}

// TestRecentOrderingAndUnseen: rows accrue newest-first from the live
// ref stream; unseen rows carry NEW until observed.
func TestRecentOrderingAndUnseen(t *testing.T) {
	seen := OpenSeen(filepath.Join(t.TempDir(), "seen.json"))
	tr := newRecentTracker(seen)
	now := time.Unix(1_800_000_000, 0)
	// The live feed exposes only next_order_ref — rows accrue as it rotates.
	for i, ref := range []string{"ORD-1", "ORD-2", "ORD-3"} {
		out := tr.ObserveFulfill(fulfillLike(ref, int64(1+i)), now.Add(time.Duration(i)*time.Second))
		if out.Orders[0].Ref != ref {
			t.Fatalf("order %d: newest-first broken: %+v", i, out.Orders)
		}
	}
	out := tr.ObserveFulfill(fulfillLike("ORD-3", 3), now.Add(4*time.Second))
	if len(out.Orders) != 3 {
		t.Fatalf("duplicate ref created a row: %d rows", len(out.Orders))
	}
	if !out.Orders[0].Unseen || !out.Orders[1].Unseen {
		t.Fatal("unseen refs must carry NEW")
	}
}

// TestProminenceGating: relevant content suppresses rotation; the calm
// loop resumes only after the linger.
// An order's age is the feed's: a restart re-observes the ref and must not show an
// order open for days as 0s, while its NEW window still runs from the wall's own
// first sight of it.
func TestOrderAgeIsTheFeeds(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	tr := newRecentTracker(OpenSeen(""))
	got := tr.ObserveFulfill(fulfillmon.Snapshot{NextOrderRef: "R1", OldestOpenAt: now.Add(-48 * time.Hour)}, now)
	if len(got.Orders) != 1 || got.Orders[0].AgeS != (48*time.Hour).Seconds() {
		t.Fatalf("orders = %+v", got.Orders)
	}
	if !got.Orders[0].Unseen {
		t.Errorf("a ref the wall never showed reads NEW however old the order is: %+v", got.Orders[0])
	}
	// No open time on the feed: the first sighting is the honest floor.
	got = newRecentTracker(OpenSeen("")).ObserveFulfill(fulfillmon.Snapshot{NextOrderRef: "R2"}, now)
	if got.Orders[0].AgeS != 0 {
		t.Errorf("age without a feed time = %v", got.Orders[0].AgeS)
	}
}

// Both observers publish the whole list: a payments read must not blank what the
// order feed said.
func TestWebReadKeepsTheOrderFeedsCounts(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	tr := newRecentTracker(OpenSeen(""))
	tr.ObserveFulfill(fulfillmon.Snapshot{OpenOrders: 1, OpenGroups: 2}, now)
	got := tr.ObserveWeb(webmon.Snapshot{}, now)
	if got.OpenOrders != 1 || got.OpenGroups != 2 || got.FeedSummary != "1 OPEN \u00b7 2 GROUPS" {
		t.Fatalf("recent = %+v", got)
	}
}

func fulfillLike(ref string, open int64) fulfillmon.Snapshot {
	return fulfillmon.Snapshot{NextOrderRef: ref, OpenOrders: open}
}

// The open orders and the oldest one's open time reach the pane whatever the ref
// rotation does: the pane states them on every page (2026-11-17).
func TestOpenOrdersCarryTheOldestOpenTime(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	opened := now.Add(-3 * time.Hour)
	got := newRecentTracker(OpenSeen("")).ObserveFulfill(fulfillmon.Snapshot{OpenOrders: 2, OpenGroups: 3, OldestOpenAt: opened}, now)
	if got.OpenOrders != 2 || got.OldestOpenTS != float64(opened.Unix()) {
		t.Fatalf("recent = %+v", got)
	}
	if none := newRecentTracker(OpenSeen("")).ObserveFulfill(fulfillmon.Snapshot{OpenOrders: 1}, now); none.OldestOpenTS != 0 {
		t.Errorf("no feed time must read as unknown, got %v", none.OldestOpenTS)
	}
}
