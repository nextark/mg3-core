package gateway

import (
	"net/http"
	"testing"
)

// TestWakeReceiptPendingWhileTheEndpointIsDark (I5): the profile surface keeps
// a remote entry's loaded identity while its endpoint is dark, so a wake reads
// the stream listener's unreachable hold — a dark entry answers
// `200 pending/unreachable`, never ready — and reads ready again once a report
// drops the entry from the unreachable list.
func TestWakeReceiptPendingWhileTheEndpointIsDark(t *testing.T) {
	t.Parallel()
	f := newClearFixture(t)
	f.s.wakeSink = func(string) error { return nil }
	f.s.SetProfiles(fakeProfiles{ProfileReport{
		Reported: true, Ready: true,
		Loaded: map[string]string{"remote-device-a": "model-o.device-a"}, // the preserved identity
	}})
	f.s.SetEntryReachability(f.sl)
	f.sl.setUnreachable([]string{"remote-device-a"})

	status, r := wakeDo(t, f, "{}")
	if status != http.StatusOK || r.State != "pending" || r.Code != causeUnreachable || r.Profile != "" {
		t.Fatalf("dark entry receipt = (%d %+v), want 200 pending/%s with no profile", status, r, causeUnreachable)
	}

	f.sl.setUnreachable(nil) // the next report lists nothing unreachable
	if status, r := wakeDo(t, f, "{}"); status != http.StatusOK || r.State != "ready" || r.Profile != "model-o-chat" {
		t.Fatalf("reachable entry receipt = (%d %+v), want 200 ready/model-o-chat", status, r)
	}
}
