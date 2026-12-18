package fulfillmon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeStatus writes a fixture wall_status.json in the test's temp dir.
func writeStatus(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wall_status.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func collectorAt(path string, now time.Time) *Collector {
	return &Collector{Path: path, StaleAfter: 90 * time.Second, Now: func() time.Time { return now }}
}

// liveShape mirrors the projection observed live on 2026-10-28.
const liveShape = `{"version": 1, "source": "site-a_manual_preorders", ` +
	`"updated_at": "2026-10-28T22:00:00.481516+00:00", ` +
	`"last_feed_success": "2026-10-28T22:00:00.481516+00:00", ` +
	`"feed_error": false, "open_orders": 1, "open_groups": 2, "blocked_groups": 0, ` +
	`"sync_errors": 0, "oldest_open_at": "2026-10-27T18:24:42.637203+00:00", ` +
	`"next_order_ref": "SITE-A-AE20BF29296A378D"}`

func TestFetchNormal(t *testing.T) {
	// Same fractional heartbeat as live; now is exactly 30s later.
	now := time.Date(2026, 10, 28, 22, 0, 30, 481516000, time.UTC)
	snap, err := collectorAt(writeStatus(t, liveShape), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.State != StateOK {
		t.Errorf("state = %q, want ok", snap.State)
	}
	if snap.OpenGroups != 2 || snap.BlockedGroups != 0 || snap.OpenOrders != 1 || snap.SyncErrors != 0 {
		t.Errorf("counters = %+v", snap)
	}
	if snap.Version != 1 || snap.NextOrderRef != "SITE-A-AE20BF29296A378D" {
		t.Errorf("version/ref = %d / %q", snap.Version, snap.NextOrderRef)
	}
	if snap.FeedError {
		t.Errorf("feed_error = true")
	}
	if snap.HeartbeatAge == nil || *snap.HeartbeatAge != 30*time.Second {
		t.Errorf("heartbeat age = %v, want 30s", snap.HeartbeatAge)
	}
	if snap.FeedAge == nil || *snap.FeedAge != 30*time.Second {
		t.Errorf("feed age = %v, want 30s", snap.FeedAge)
	}
	if snap.OK != true || snap.Stale != false {
		t.Errorf("ok/stale = %v/%v", snap.OK, snap.Stale)
	}
}

func TestFetchEmptyValid(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	snap, err := collectorAt(writeStatus(t, `{}`), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	// No heartbeat and no feed age: stale, not an error.
	if snap.State != StateStale {
		t.Errorf("state = %q, want stale", snap.State)
	}
	if snap.OpenGroups != 0 || snap.BlockedGroups != 0 {
		t.Errorf("counters = %+v", snap)
	}
	if snap.HeartbeatAge != nil || snap.FeedAge != nil {
		t.Errorf("ages = %v / %v, want nil", snap.HeartbeatAge, snap.FeedAge)
	}
}

func TestFetchStale(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	body := `{"updated_at": "2026-10-28T20:00:00+00:00", "last_feed_success": "2026-10-28T21:59:00+00:00"}`
	snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.State != StateStale || !snap.Stale || snap.OK {
		t.Errorf("snap = %+v", snap)
	}
	if snap.HeartbeatAge == nil || *snap.HeartbeatAge != 2*time.Hour {
		t.Errorf("heartbeat age = %v", snap.HeartbeatAge)
	}
}

func TestFetchFeedError(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	fresh := `"updated_at": "2026-10-28T21:59:30+00:00", "last_feed_success": "2026-10-28T21:59:30+00:00"`
	for name, body := range map[string]string{
		"bool":   `{` + fresh + `, "feed_error": true}`,
		"string": `{` + fresh + `, "feed_error": "binance 451"}`,
	} {
		t.Run(name, func(t *testing.T) {
			snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if snap.State != StateFeedError {
				t.Errorf("state = %q, want feed_error", snap.State)
			}
			if !snap.FeedError || snap.OK {
				t.Errorf("snap = %+v", snap)
			}
			if name == "string" && snap.FeedErrorText != "binance 451" {
				t.Errorf("feed error text = %q", snap.FeedErrorText)
			}
		})
	}
}

func TestFetchMalformed(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	for name, body := range map[string]string{
		"not_json":      "this is not json",
		"not_object":    `[]`,
		"truncated":     `{"open_groups": 2`,
		"garbage_count": `{"open_groups": {"nested": 1}}`,
		"garbage_flag":  `{"feed_error": [1,2]}`,
		"garbage_ref":   `{"next_order_ref": {"x": 1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
			if err == nil || !IsKind(err, KindMalformed) {
				t.Fatalf("Fetch err = %v, want malformed", err)
			}
			if snap.State != StateOffline {
				t.Errorf("state = %q, want offline alongside the error", snap.State)
			}
		})
	}
}

func TestFetchGarbageTimestampsDegradeToStale(t *testing.T) {
	// Per-field age garbage degrades to "missing" (stale), like the old wall.
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	body := `{"updated_at": "yesterday", "last_feed_success": 1761680000, "open_groups": 1}`
	snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.State != StateStale {
		t.Errorf("state = %q, want stale", snap.State)
	}
	if snap.HeartbeatAge != nil || snap.FeedAge != nil {
		t.Errorf("ages = %v / %v, want nil", snap.HeartbeatAge, snap.FeedAge)
	}
	if snap.OpenGroups != 1 {
		t.Errorf("open groups = %d", snap.OpenGroups)
	}
}

func TestFetchNumericStringsTolerated(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	body := `{"version": "2", "open_groups": "5", "blocked_groups": "0",
		"updated_at": "2026-10-28T21:59:30+00:00", "last_feed_success": "2026-10-28T21:59:30+00:00"}`
	snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.Version != 2 || snap.OpenGroups != 5 || snap.State != StateOK {
		t.Errorf("snap = %+v", snap)
	}
}

func TestFetchMissingFile(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	snap, err := collectorAt(filepath.Join(t.TempDir(), "nope.json"), now).Fetch(context.Background())
	if err == nil || !IsKind(err, KindUnavailable) {
		t.Fatalf("Fetch err = %v, want unavailable", err)
	}
	if snap.State != StateOffline {
		t.Errorf("state = %q, want offline", snap.State)
	}
}

func TestFetchCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snap, err := collectorAt(writeStatus(t, "{}"), time.Now()).Fetch(ctx)
	if err == nil || !IsKind(err, KindUnavailable) {
		t.Fatalf("Fetch err = %v, want unavailable", err)
	}
	if snap.State != StateOffline {
		t.Errorf("state = %q", snap.State)
	}
}

func TestNewEnvOverrides(t *testing.T) {
	t.Setenv("MG3_ORDER_FULFILLMENT_WALL_STATUS", "/tmp/fake-wall.json")
	t.Setenv("MG3_ORDER_FULFILLMENT_STALE_SECONDS", "120")
	c := New()
	if c.Path != "/tmp/fake-wall.json" {
		t.Errorf("path = %q", c.Path)
	}
	if c.StaleAfter != 120*time.Second {
		t.Errorf("stale after = %v", c.StaleAfter)
	}
	// The clamp only guards misconfiguration below 30s.
	c.StaleAfter = time.Second
	if got := c.staleAfter(); got != minStaleAfter {
		t.Errorf("staleAfter() = %v, want %v", got, minStaleAfter)
	}
}

func TestThresholdBoundary(t *testing.T) {
	now := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	body := `{"updated_at": "2026-10-28T21:58:30+00:00", "last_feed_success": "2026-10-28T21:58:30+00:00"}`
	// Exactly 90s old: at the threshold, still fresh.
	snap, err := collectorAt(writeStatus(t, body), now).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.State != StateOK {
		t.Errorf("state = %q, want ok at the 90s boundary", snap.State)
	}
}
