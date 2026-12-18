package adapt

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/inquiriesmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/siteinboxmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

var testAt = time.Unix(1_800_000_000, 0)

// The state mapping is identity-stable: probe states land on the schema
// enum the lane renders.
func TestFromInquiriesStateMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   inquiriesmon.State
		want state.InquiriesState
	}{
		{inquiriesmon.StateOK, state.InqOK},
		{inquiriesmon.StateUnavailable, state.InqUnavailable},
		{inquiriesmon.StateStale, state.InqStale},
		{inquiriesmon.StateOffline, state.InqOffline},
		{inquiriesmon.StateFeedError, state.InqFeedError},
		{inquiriesmon.State("bogus"), state.InqUnknown},
	}
	for _, c := range cases {
		if got := FromInquiries(inquiriesmon.Snapshot{State: c.in}).State; got != c.want {
			t.Errorf("FromInquiries(%q).State = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFromInquiriesCounts(t *testing.T) {
	t.Parallel()
	g := time.Unix(1_800_000_000, 0)
	got := FromInquiries(inquiriesmon.Snapshot{
		State: inquiriesmon.StateOK, Total: 6, Received: 2, InProgress: 2,
		Completed: 1, Other: 1, Complete: true, GeneratedAt: g,
	})
	want := state.Inquiries{State: state.InqOK, Total: 6, Received: 2, InProgress: 2,
		Completed: 1, Other: 1, Complete: true, GeneratedAt: g}
	if got != want {
		t.Fatalf("FromInquiries = %+v, want %+v", got, want)
	}
}

// The alert table mirrors the ORDER INBOX honesty semantics; a healthy
// feed is valid-empty.
func TestInquiriesAlerts(t *testing.T) {
	t.Parallel()
	if items := InquiriesAlerts(inquiriesmon.Snapshot{State: inquiriesmon.StateOK}); items != nil {
		t.Fatalf("ok feed must be valid-empty, got %+v", items)
	}
	cases := []struct {
		state inquiriesmon.State
		sev   state.Severity
		head  string
	}{
		{inquiriesmon.StateFeedError, state.SeverityBad, "SITE-B INQUIRIES FEED FAILED"},
		{inquiriesmon.StateOffline, state.SeverityBad, "SITE-B INQUIRIES OFFLINE"},
		{inquiriesmon.StateUnavailable, state.SeverityWarn, "SITE-B INQUIRIES UNAVAILABLE"},
		{inquiriesmon.StateStale, state.SeverityWarn, "SITE-B INQUIRIES STALE"},
		{inquiriesmon.State("bogus"), state.SeverityWarn, "SITE-B INQUIRIES STALE"},
	}
	for _, c := range cases {
		items := InquiriesAlerts(inquiriesmon.Snapshot{State: c.state})
		if len(items) != 1 {
			t.Fatalf("%s: items = %+v, want one", c.state, items)
		}
		if items[0].Severity != c.sev || items[0].Headline != c.head {
			t.Errorf("%s: item = %s %q, want %s %q", c.state,
				items[0].Severity, items[0].Headline, c.sev, c.head)
		}
		if len(items[0].Evidence) == 0 {
			t.Errorf("%s: evidence billboards missing", c.state)
		}
	}
}

// Evidence never carries customer content: only counts and feed age.
func TestInquiriesAlertEvidenceIsPrivate(t *testing.T) {
	t.Parallel()
	items := InquiriesAlerts(inquiriesmon.Snapshot{
		State: inquiriesmon.StateStale, Total: 3, Received: 1, InProgress: 1,
		Completed: 1, At: time.Unix(1_800_000_100, 0),
		GeneratedAt: time.Unix(1_800_000_000, 0),
	})
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	for _, line := range items[0].Evidence {
		if strings.Contains(strings.ToLower(line), "name") ||
			strings.Contains(strings.ToLower(line), "email") ||
			strings.Contains(strings.ToLower(line), "phone") ||
			strings.Contains(strings.ToLower(line), "note") {
			t.Errorf("evidence line looks like customer content: %q", line)
		}
	}
}

// A failed read (feed_error/offline/unavailable) carries no measured
// counts, so its alert evidence is the explicit "no inquiry data
// published" — never fabricated zeros.
func TestInquiriesAlertsFailedReadEvidenceHasNoZeros(t *testing.T) {
	t.Parallel()
	for _, st := range []inquiriesmon.State{
		inquiriesmon.StateFeedError, inquiriesmon.StateOffline, inquiriesmon.StateUnavailable,
	} {
		items := InquiriesAlerts(inquiriesmon.Snapshot{State: st})
		if len(items) != 1 {
			t.Fatalf("%s: items = %+v", st, items)
		}
		ev := items[0].Evidence
		if len(ev) != 1 || ev[0] != "no inquiry data published" {
			t.Errorf("%s: evidence = %q, want [no inquiry data published]", st, ev)
		}
	}
	// Contrast: a measured stale read carries real counts.
	items := InquiriesAlerts(inquiriesmon.Snapshot{
		State: inquiriesmon.StateStale, Total: 3, Received: 1,
		InProgress: 1, Completed: 1, At: testAt, GeneratedAt: testAt.Add(-time.Minute),
	})
	if len(items) != 1 || len(items[0].Evidence) < 2 || items[0].Evidence[0] != "inquiries: 3" {
		t.Fatalf("stale evidence = %+v, want measured counts", items)
	}
	// The state mapping agrees: failed reads are not "has data".
	if FromInquiries(inquiriesmon.Snapshot{State: inquiriesmon.StateFeedError}).HasData() {
		t.Fatal("feed_error must map to HasData false")
	}
}

func TestFromSiteInbox(t *testing.T) {
	t.Parallel()
	got := FromSiteInbox(siteinboxmon.Snapshot{Lanes: []siteinboxmon.Lane{
		{Name: siteinboxmon.LaneSiteB, State: "failed", Result: "failed", Found: true},
		{Name: siteinboxmon.LaneSiteC, State: "active", Result: "success", Found: true},
	}})
	if len(got.Lanes) != 2 {
		t.Fatalf("lanes = %+v", got.Lanes)
	}
	if got.Watch(siteinboxmon.LaneSiteB) != "FAILED" {
		t.Errorf("siteb = %q, want FAILED", got.Watch(siteinboxmon.LaneSiteB))
	}
	if got.Watch(siteinboxmon.LaneSiteC) != "WATCHING" {
		t.Errorf("sitec = %q, want WATCHING", got.Watch(siteinboxmon.LaneSiteC))
	}
	if got.Watch("Nope") != "" {
		t.Errorf("absent lane must report the empty (UNKNOWN) state")
	}
}
