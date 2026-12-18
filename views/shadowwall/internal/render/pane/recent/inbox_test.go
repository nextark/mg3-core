package recent

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

var testNow = time.Unix(1_800_000_000, 0)

// lineTexts joins the projection's text+value for content assertions.
func lineTexts(lines []inboxLine) string {
	parts := make([]string, len(lines))
	for i, l := range lines {
		parts[i] = l.text + "=" + l.value
	}
	return strings.Join(parts, "\n")
}

// findLine returns the plain line whose text starts with prefix.
func findLine(t *testing.T, lines []inboxLine, prefix string) inboxLine {
	t.Helper()
	for _, l := range lines {
		if l.value == "" && strings.HasPrefix(l.text, prefix) {
			return l
		}
	}
	t.Fatalf("no line with prefix %q in %q", prefix, lineTexts(lines))
	return inboxLine{}
}

// findRow returns the instrument row with the given label.
func findRow(t *testing.T, lines []inboxLine, label string) inboxLine {
	t.Helper()
	for _, l := range lines {
		if l.text == label && l.value != "" {
			return l
		}
	}
	t.Fatalf("no row %q in %q", label, lineTexts(lines))
	return inboxLine{}
}

// Fresh feed with mixed statuses projects the lane's exact fields:
// total, counts by status and the fresh timestamp age.
// feedTagLine finds the freshness tag: the one line drawn inline on the count's row.
func feedTagLine(t *testing.T, lines []inboxLine) inboxLine {
	t.Helper()
	for _, l := range lines {
		if l.inline {
			return l
		}
	}
	t.Fatalf("no inline freshness tag in %v", lines)
	return inboxLine{}
}

func TestInboxLinesFreshMixed(t *testing.T) {
	t.Parallel()
	inq := state.Inquiries{
		State: state.InqOK, Total: 12, Received: 3, InProgress: 2,
		Completed: 7, Other: 0, Complete: true,
		GeneratedAt: testNow.Add(-30 * time.Second),
	}
	lines := inboxLines(inq, state.InboxWatchers{Lanes: []state.InboxWatch{
		{Name: "SITE-B", Display: "WATCHING"}, {Name: "SITE-C", Display: "FAILED"},
	}}, testNow)

	if got := findLine(t, lines, "12 INQUIRIES").text; got != "12 INQUIRIES" {
		t.Errorf("value = %q", got)
	}
	for label, want := range map[string]string{
		"RECEIVED": "3", "IN PROGRESS": "2", "COMPLETED": "7", "OTHER": "0",
	} {
		if got := findRow(t, lines, label).value; got != want {
			t.Errorf("%s = %q, want %q", label, got, want)
		}
	}
	tag := feedTagLine(t, lines)
	if tag.text != "FRESH \u00b7 30s" {
		t.Errorf("freshness = %q, want the generatedAt age", tag.text)
	}
	if tag.tone != toneOK {
		t.Errorf("fresh tag tone = %v, want ok", tag.tone)
	}
	if got := findRow(t, lines, "SITE-B"); got.value != "WATCHING" || got.tone != toneOK {
		t.Errorf("siteb watcher = %q (%v)", got.value, got.tone)
	}
	if got := findRow(t, lines, "SITE-C"); got.value != "FAILED" || got.tone != toneCrit {
		t.Errorf("sitec watcher = %q (%v)", got.value, got.tone)
	}
}

// An empty FRESH feed is REAL data: zero counts and a fresh timestamp —
// never the absent-state placeholder.
func TestInboxLinesEmptyFreshIsRealZero(t *testing.T) {
	t.Parallel()
	lines := inboxLines(state.Inquiries{
		State: state.InqOK, Total: 0, GeneratedAt: testNow.Add(-5 * time.Second),
	}, state.InboxWatchers{}, testNow)
	if got := findLine(t, lines, "0 INQUIRIES").text; got != "0 INQUIRIES" {
		t.Errorf("value = %q, want the real zero", got)
	}
	for _, label := range []string{"RECEIVED", "IN PROGRESS", "COMPLETED", "OTHER"} {
		if got := findRow(t, lines, label).value; got != "0" {
			t.Errorf("%s = %q, want the real zero", label, got)
		}
	}
	tag := feedTagLine(t, lines)
	if tag.text != "FRESH \u00b7 5s" {
		t.Errorf("freshness = %q, want the fresh timestamp age", tag.text)
	}
	if tag.tone != toneOK {
		t.Errorf("tone = %v, want ok", tag.tone)
	}
}

// available:false renders the explicit unavailable state: placeholder
// value, NO count rows (never zero-as-data), warn tone.
func TestInboxLinesUnavailable(t *testing.T) {
	t.Parallel()
	lines := inboxLines(state.Inquiries{State: state.InqUnavailable},
		state.InboxWatchers{}, testNow)
	all := lineTexts(lines)
	if strings.Contains(all, "RECEIVED") || strings.Contains(all, "COMPLETED") ||
		strings.Contains(all, "OTHER") {
		t.Errorf("unavailable lane must carry no counts:\n%s", all)
	}
	if !strings.Contains(all, "\u2014 INQUIRIES=") {
		t.Errorf("unavailable lane must show the absent placeholder:\n%s", all)
	}
	tag := feedTagLine(t, lines)
	if tag.text != "UNAVAILABLE" || tag.tone != toneWarn {
		t.Errorf("tag = %q (%v), want UNAVAILABLE / warn", tag.text, tag.tone)
	}
}

// A broken/oversize report (feed_error) is a FAILED read, not measured
// data: parse is atomic, so the lane renders the em-dash placeholder +
// FAILED and NO count rows — exactly like a missing file (offline).
// Showing zeros there would fabricate data the wire never carried.
// Positive contrast: a fresh feed with counts renders the counts.
func TestInboxLinesFeedErrorRendersAbsentNotZero(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		inq  state.Inquiries
		tag  string
	}{
		{"feed_error", state.Inquiries{State: state.InqFeedError}, "FAILED"},
		{"offline", state.Inquiries{State: state.InqOffline}, "OFFLINE"},
		// Stray counts on a failure state are ignored (the wire can never
		// produce them — parse is atomic): zero-as-data stays impossible.
		{"feed_error with stray counts",
			state.Inquiries{State: state.InqFeedError, Total: 2, Received: 2}, "FAILED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lines := inboxLines(tc.inq, state.InboxWatchers{}, testNow)
			if got := findLine(t, lines, "\u2014 INQUIRIES").text; got != "\u2014 INQUIRIES" {
				t.Errorf("value = %q, want the absent placeholder", got)
			}
			tag := feedTagLine(t, lines)
			if tag.text != tc.tag || tag.tone != toneCrit {
				t.Errorf("tag = %q (%v), want %s / crit", tag.text, tag.tone, tc.tag)
			}
			for _, l := range lines {
				if l.value == "" {
					continue
				}
				switch l.text {
				case "RECEIVED", "IN PROGRESS", "COMPLETED", "OTHER":
					t.Errorf("count row %q=%q rendered on a failed read:\n%s",
						l.text, l.value, lineTexts(lines))
				}
			}
		})
	}
	// Positive contrast: a fresh feed with counts renders the counts.
	ok := inboxLines(state.Inquiries{State: state.InqOK, Total: 2, Received: 2,
		GeneratedAt: testNow}, state.InboxWatchers{}, testNow)
	if got := findLine(t, ok, "2 INQUIRIES").text; got != "2 INQUIRIES" {
		t.Errorf("fresh total missing: %q", got)
	}
	if got := findRow(t, ok, "RECEIVED").value; got != "2" {
		t.Errorf("fresh count row missing: %q", got)
	}
}

// Stale generatedAt keeps the counts and shows the honest STALE age.
func TestInboxLinesStale(t *testing.T) {
	t.Parallel()
	lines := inboxLines(state.Inquiries{
		State: state.InqStale, Total: 4, Received: 4,
		GeneratedAt: testNow.Add(-22 * time.Minute),
	}, state.InboxWatchers{}, testNow)
	tag := feedTagLine(t, lines)
	if tag.text != "STALE \u00b7 22m" || tag.tone != toneWarn {
		t.Errorf("stale tag = %q (%v)", tag.text, tag.tone)
	}
	if got := findLine(t, lines, "4 INQUIRIES").text; got != "4 INQUIRIES" {
		t.Errorf("counts must survive staleness: %q", got)
	}
}

// Never-sampled and unknown watcher lanes render UNKNOWN — never a
// fabricated state.
func TestInboxLinesUnknownStates(t *testing.T) {
	t.Parallel()
	lines := inboxLines(state.Inquiries{}, state.InboxWatchers{}, testNow)
	tag := feedTagLine(t, lines)
	if tag.text != "UNKNOWN" || tag.tone != toneMuted {
		t.Errorf("unknown tag = %q (%v)", tag.text, tag.tone)
	}
	for _, label := range []string{"SITE-B", "SITE-C"} {
		l := findRow(t, lines, label)
		if l.value != "UNKNOWN" || l.tone != toneMuted {
			t.Errorf("%s = %q (%v), want UNKNOWN / muted", label, l.value, l.tone)
		}
	}
}

// The projection can only ever render counts, timestamps and status
// labels: every line matches its allowed shape (nothing else is
// constructible — mailbox content cannot reach the wall).
var (
	allowedPlain = []*regexp.Regexp{
		regexp.MustCompile(`^INBOXES // OPERATIONS$`),
		regexp.MustCompile(`^(—|\d+) INQUIRIES$`),
		regexp.MustCompile(`^(FRESH|STALE|UNAVAILABLE|OFFLINE|FAILED|UNKNOWN)( · \d+[smh])?$`),
		regexp.MustCompile(`^MAIL WATCHERS$`),
		regexp.MustCompile(`^MAILBOX CONTENT$`),
		regexp.MustCompile(`^STAYS PRIVATE$`),
	}
	allowedRowLabel = regexp.MustCompile(`^(RECEIVED|IN PROGRESS|COMPLETED|OTHER|SITE-B|SITE-C)$`)
	allowedRowValue = regexp.MustCompile(`^(\d+|WATCHING|NOT INSTALLED|FAILED|OFFLINE|UNKNOWN)$`)
)

func TestInboxLinesOnlyRenderAllowedShapes(t *testing.T) {
	t.Parallel()
	states := []state.InquiriesState{state.InqOK, state.InqStale, state.InqUnavailable,
		state.InqOffline, state.InqFeedError, state.InqUnknown}
	for _, st := range states {
		lines := inboxLines(state.Inquiries{State: st, Total: 9, Received: 1,
			InProgress: 2, Completed: 3, Other: 3, GeneratedAt: testNow},
			state.InboxWatchers{Lanes: []state.InboxWatch{
				{Name: "SITE-B", Display: "FAILED"}, {Name: "SITE-C", Display: "NOT INSTALLED"}}},
			testNow)
		for _, l := range lines {
			if l.value != "" {
				if !allowedRowLabel.MatchString(l.text) || !allowedRowValue.MatchString(l.value) {
					t.Errorf("state %s: row %q=%q is outside the allowed privacy shapes", st, l.text, l.value)
				}
				continue
			}
			ok := false
			for _, re := range allowedPlain {
				if re.MatchString(l.text) {
					ok = true
					break
				}
			}
			if !ok {
				t.Errorf("state %s: line %q is outside the allowed privacy shapes", st, l.text)
			}
		}
	}
}

// ---- rendered pixels ----

func inboxFrame(t *testing.T, inq state.Inquiries, watch state.InboxWatchers) []byte {
	t.Helper()
	sans, mono := panetest.Fonts(t)
	l := NewList("recent", sans, mono)
	fresh := panetest.Fresh()
	fresh.Inquiries = state.DomainFreshness{LastOK: panetest.Now()}
	fresh.Inbox = state.DomainFreshness{LastOK: panetest.Now()}
	fresh.Recent = state.DomainFreshness{LastOK: panetest.Now()}
	view := panetest.View(&state.Snapshot{Inquiries: inq, Inbox: watch, Fresh: fresh})
	// The pane cycles its sources: one hold and one slide on, the inquiries are up.
	l.Update(sourceHold+sourceSlide+0.1, view)
	l.Update(sourceHold+sourceSlide+0.1, view)
	return panetest.Frame(t, l, render.Rect{X: 0, Y: 0, W: 320, H: 400}, view, 10)
}

// The lane's states visibly change the rendered pane (fresh vs stale vs
// unavailable vs empty-fresh vs feed-error are all distinguishable
// frames — in particular a failed read never renders like a real zero).
func TestInboxStatesRenderDifferently(t *testing.T) {
	t.Parallel()
	fresh := inboxFrame(t, state.Inquiries{State: state.InqOK, Total: 12,
		Received: 3, Completed: 9, GeneratedAt: testNow}, state.InboxWatchers{})
	empty := inboxFrame(t, state.Inquiries{State: state.InqOK,
		GeneratedAt: testNow}, state.InboxWatchers{})
	unavail := inboxFrame(t, state.Inquiries{State: state.InqUnavailable}, state.InboxWatchers{})
	stale := inboxFrame(t, state.Inquiries{State: state.InqStale, Total: 12,
		Received: 3, Completed: 9, GeneratedAt: testNow.Add(-30 * time.Minute)},
		state.InboxWatchers{})
	offline := inboxFrame(t, state.Inquiries{State: state.InqOffline}, state.InboxWatchers{})
	feedErr := inboxFrame(t, state.Inquiries{State: state.InqFeedError}, state.InboxWatchers{})

	frames := map[string][]byte{"fresh": fresh, "empty-fresh": empty,
		"unavailable": unavail, "stale": stale, "offline": offline,
		"feed-error": feedErr}
	for name, f := range frames {
		if panetest.Diff(f, panetest.Background(640, 400)) == 0 {
			t.Errorf("%s frame drew nothing", name)
		}
	}
	for _, pair := range [][2]string{{"fresh", "empty-fresh"}, {"empty-fresh", "unavailable"},
		{"fresh", "stale"}, {"unavailable", "offline"},
		{"empty-fresh", "feed-error"}, {"offline", "feed-error"}} {
		a, b := frames[pair[0]], frames[pair[1]]
		if panetest.Diff(a, b) == 0 {
			t.Errorf("%s and %s render identically", pair[0], pair[1])
		}
	}
}
