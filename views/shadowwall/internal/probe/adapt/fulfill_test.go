package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/fulfillmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromFulfillOK(t *testing.T) {
	// Valid-empty: a healthy feed yields no alert items at all.
	if items := FromFulfill(fulfillmon.Snapshot{State: fulfillmon.StateOK, OpenGroups: 3}); items != nil {
		t.Errorf("state ok must yield no items, got %+v", items)
	}
}

func TestFromFulfillFeedError(t *testing.T) {
	items := FromFulfill(fulfillmon.Snapshot{
		State: fulfillmon.StateFeedError, FeedError: true, FeedErrorText: "channel site-a timeout",
		OpenGroups: 4, BlockedGroups: 2,
	})
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Severity != state.SeverityBad || it.Headline != "ORDER INBOX FEED FAILED" {
		t.Errorf("item = %+v, want bad ORDER INBOX FEED FAILED", it)
	}
	want := []string{"feed error: channel site-a timeout", "open groups: 4", "blocked groups: 2"}
	if len(it.Evidence) != len(want) {
		t.Fatalf("evidence = %v, want %v", it.Evidence, want)
	}
	for i := range want {
		if it.Evidence[i] != want[i] {
			t.Errorf("evidence[%d] = %q, want %q", i, it.Evidence[i], want[i])
		}
	}
}

func TestFromFulfillOfflineAndStale(t *testing.T) {
	offline := FromFulfill(fulfillmon.Snapshot{State: fulfillmon.StateOffline})
	if len(offline) != 1 || offline[0].Severity != state.SeverityBad || offline[0].Headline != "ORDER INBOX OFFLINE" {
		t.Errorf("offline item = %+v", offline)
	}
	stale := FromFulfill(fulfillmon.Snapshot{State: fulfillmon.StateStale, OpenGroups: 1})
	if len(stale) != 1 || stale[0].Severity != state.SeverityWarn || stale[0].Headline != "ORDER INBOX STALE" {
		t.Errorf("stale item = %+v", stale)
	}
}

func TestFromFulfillUnknownStateClamp(t *testing.T) {
	items := FromFulfill(fulfillmon.Snapshot{State: "glitchy"})
	if len(items) != 1 || items[0].Severity != state.SeverityWarn || items[0].Headline != "ORDER INBOX STALE" {
		t.Errorf("unknown state must clamp to warn ORDER INBOX STALE, got %+v", items)
	}
}

func TestFromFulfillEvidenceWithoutFeedText(t *testing.T) {
	items := FromFulfill(fulfillmon.Snapshot{State: fulfillmon.StateFeedError, FeedError: true})
	it := items[0]
	if len(it.Evidence) != 2 || it.Evidence[0] != "open groups: 0" || it.Evidence[1] != "blocked groups: 0" {
		t.Errorf("evidence = %v, want open/blocked lines only", it.Evidence)
	}
}
