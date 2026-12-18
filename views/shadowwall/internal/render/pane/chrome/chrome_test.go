package chrome

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func freshView(snap *state.Snapshot) state.View {
	snap.Fresh = panetest.Fresh()
	return panetest.View(snap)
}

func headerSnap(cpuPct, tempA, tempB float64) *state.Snapshot {
	return &state.Snapshot{
		System: state.SystemVitals{CPUPct: cpuPct, MemUsed: 41 << 30, MemTotal: 64 << 30},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", TempC: tempA, PowerW: 214, UtilPct: 30},
			{ID: "card-b", TempC: tempB, PowerW: 96, UtilPct: 5},
		}},
	}
}

func TestHeaderValuesChange(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	r := render.Rect{X: 0, Y: 0, W: 600, H: 60}
	a := panetest.Frame(t, h, r, freshView(headerSnap(10, 40, 30)), 10)
	b := panetest.Frame(t, h, r, freshView(headerSnap(90, 80, 70)), 10)
	if panetest.Diff(a, b) == 0 {
		t.Fatal("header pixels do not react to values")
	}
}

func TestHeaderStaleDimsPerThird(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	r := render.Rect{X: 0, Y: 0, W: 600, H: 60}
	// Fresh instance and stale instance settle with identical dt so the
	// ambient pulse phases line up before the comparison frame.
	hl := NewHeader("header", sans, mono, "card-a", "card-b")
	live := panetest.Frame(t, hl, r, freshView(headerSnap(50, 60, 50)), 10)

	hs := NewHeader("header", sans, mono, "card-a", "card-b")
	snap := headerSnap(50, 60, 50)
	snap.Fresh = panetest.Fresh()
	snap.Fresh.GPU = state.DomainFreshness{LastOK: panetest.Now().Add(-90 * time.Second)}
	stale := panetest.Frame(t, hs, r, panetest.View(snap), 10)

	if panetest.Diff(live, stale) == 0 {
		t.Fatal("stale thirds indistinguishable")
	}
	third := 600 / 3
	sysSum := panetest.RegionLum(stale, 640, render.Rect{X: 0, Y: 0, W: third, H: 60})
	gpuSum := panetest.RegionLum(stale, 640, render.Rect{X: third, Y: 0, W: 2 * third, H: 60})
	liveGPU := panetest.RegionLum(live, 640, render.Rect{X: third, Y: 0, W: 2 * third, H: 60})
	if gpuSum >= liveGPU {
		t.Fatal("GPU thirds not dimmed")
	}
	liveSys := panetest.RegionLum(live, 640, render.Rect{X: 0, Y: 0, W: third, H: 60})
	if sysSum < liveSys*0.9 {
		t.Fatal("fresh SYS third dimmed by GPU staleness")
	}
}

// The overall state is always answered in the same place: a calm line, or the alert
// in its severity's color, rotating through the set.
func TestAlertPaneStates(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	th := panetest.Theme()
	r := render.Rect{X: 0, Y: 0, W: 600, H: 120}
	a := NewAlertBand("alerts", sans, mono)

	quiet := panetest.Frame(t, a, r, freshView(&state.Snapshot{}), 10)
	if panetest.Diff(panetest.Background(600, 120), quiet) == 0 {
		t.Fatal("a quiet pane drew nothing: it must say so")
	}
	if panetest.HasColor(quiet, th.Crit, 8) || panetest.HasColor(quiet, th.Warn, 8) {
		t.Fatal("a quiet pane carries an alert color")
	}

	two := &state.Snapshot{Alerts: state.Alerts{
		Items: []state.Alert{
			{Severity: state.SeverityBad, Headline: "Desk DOWN", Evidence: []string{"feed 14m"}},
			{Severity: state.SeverityWarn, Headline: "FAIL job", Evidence: []string{"job failed: job"}},
		},
		Anomalies: 2,
	}}
	loud := panetest.Frame(t, a, r, freshView(two), 0.016)
	if !panetest.HasColor(loud, th.Crit, 8) {
		t.Fatal("a BAD alert not in the crit color")
	}
	a.Update(alertRotateS, freshView(two))
	rot := panetest.Frame(t, a, r, freshView(two), 0.016)
	if panetest.Diff(loud, rot) == 0 {
		t.Fatal("the pane did not rotate to the next alert")
	}

	warn := NewAlertBand("alerts", sans, mono)
	amber := panetest.Frame(t, warn, r, freshView(&state.Snapshot{Alerts: state.Alerts{
		Items: []state.Alert{{Severity: state.SeverityWarn, Headline: "FAIL job"}}, Anomalies: 1}}), 10)
	if panetest.HasColor(amber, th.Crit, 8) || !panetest.HasColor(amber, th.Warn, 8) {
		t.Fatal("a WARN set must read amber, never red")
	}
}

// ALL CLEAR is a claim about current readings. Any source behind the alerts going
// stale takes the claim away, and a standing alert says its reading is old.
func TestAlertPaneDoesNotClaimClearOnStaleSources(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	r := render.Rect{W: 600, H: 120}
	texts := func(view state.View) string {
		t.Helper()
		a := NewAlertBand("alerts", sans, mono)
		a.Layout(r, panetest.Theme())
		a.Update(0.1, view)
		mb := render.NewMemoryBackend()
		if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
			t.Fatal(err)
		}
		tr := render.NewInkTracker(mb.Canvas())
		a.Draw(tr)
		if v := tr.Violations(); len(v) > 0 {
			t.Fatalf("alert pane broke ink integrity: %v", v)
		}
		return inkJoined(tr)
	}
	if got := texts(freshView(&state.Snapshot{})); !strings.Contains(got, "ALL CLEAR") {
		t.Errorf("fresh and quiet = %q, want ALL CLEAR", got)
	}
	for _, d := range alertSources {
		snap := &state.Snapshot{}
		view := freshView(snap)
		f := snap.Fresh.For(d)
		f.LastOK = view.Now.Add(-time.Hour)
		f.Every = time.Minute
		switch d {
		case state.DomainAlerts:
			snap.Fresh.Alerts = f
		case state.DomainIncidents:
			snap.Fresh.Incidents = f
		case state.DomainInquiries:
			snap.Fresh.Inquiries = f
		case state.DomainWatch:
			snap.Fresh.Watch = f
		}
		got := texts(view)
		if strings.Contains(got, "ALL CLEAR") || !strings.Contains(got, "STALE") {
			t.Errorf("%s stale, quiet pane = %q, want no claim and a stale label", d, got)
		}
		snap.Alerts = state.Alerts{Anomalies: 1, Items: []state.Alert{{
			Severity: state.SeverityWarn, Headline: "FAIL job", Evidence: []string{"job failed"}}}}
		got = texts(view)
		if !strings.Contains(got, "FAIL job") || !strings.Contains(got, "STALE") {
			t.Errorf("%s stale, standing alert = %q, want the alert and a stale label", d, got)
		}
	}
}

func feedFrame(t *testing.T, evs state.Events, rect render.Rect) (*EventFeed, *render.InkTracker) {
	t.Helper()
	sans, mono := panetest.Fonts(t)
	f := NewEventFeed("feed", sans, mono)
	f.Layout(rect, panetest.Theme())
	f.Update(0.1, freshView(&state.Snapshot{Events: evs}))
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: rect.W, Height: rect.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	f.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("feed broke ink integrity: %v", v)
	}
	return f, tr
}

// drawFeed draws the feed as it stands now into a fresh tracker.
func drawFeed(t *testing.T, f *EventFeed, rect render.Rect) *render.InkTracker {
	t.Helper()
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: rect.W, Height: rect.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	f.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("feed broke ink integrity: %v", v)
	}
	return tr
}

func inkJoined(tr *render.InkTracker) string {
	var b strings.Builder
	for _, tx := range tr.Texts {
		b.WriteString(tx.S + "\n")
	}
	return b.String()
}

// The feed draws the stream: newest at the top, a repeat counted, a relative age on
// every row, and no filler when there is nothing to say.
func TestFeedDrawsTheStream(t *testing.T) {
	t.Parallel()
	now := panetest.Now()
	evs := state.Events{Seq: 3, Items: []state.Event{
		{Text: "NEW ORDER R1", Severity: state.SeverityWarn, At: now.Add(-2 * time.Minute), Count: 1},
		{Text: "JOB coder", At: now.Add(-3 * time.Hour), Count: 7},
	}}
	_, tr := feedFrame(t, evs, render.Rect{W: 400, H: 400})
	got := inkJoined(tr)
	for _, want := range []string{"NEW ORDER R1", "JOB coder \u00d77", "2m", "3h"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	first, last := -1, -1
	for _, tx := range tr.Texts {
		if tx.S == "NEW ORDER R1" {
			first = tx.Y
		}
		if tx.S == "JOB coder \u00d77" {
			last = tx.Y
		}
	}
	if first >= last {
		t.Errorf("newest must lead: y %d vs %d", first, last)
	}
	_, empty := feedFrame(t, state.Events{}, render.Rect{W: 400, H: 400})
	if got := inkJoined(empty); !strings.Contains(got, "NOTHING YET") || strings.Contains(got, "\u2014") {
		t.Errorf("empty feed = %q, want one calm line and no filler", got)
	}
}

// A long event breaks once at a word or hyphen, a name with neither breaks at the
// width, and past the second line it ellipsizes: nothing overflows the column.
func TestFeedBreaksLongEvents(t *testing.T) {
	t.Parallel()
	now := panetest.Now()
	f, tr := feedFrame(t, state.Events{Seq: 1, Items: []state.Event{
		{Text: "short", At: now, Count: 1},
		{Text: "FAIL mg3-council-autonomous-digest", At: now, Count: 1},
		{Text: strings.Repeat("word ", 40), At: now, Count: 1},
		{Text: strings.Repeat("unbreakable", 20), At: now, Count: 1},
	}}, render.Rect{W: 200, H: 400})
	if f.rows[0].n != 1 {
		t.Errorf("a short event wrapped: %+v", f.rows[0])
	}
	if !strings.HasPrefix(f.rows[1].lines[0], "FAIL") || f.rows[1].n != 2 {
		t.Errorf("unit row = %+v", f.rows[1].lines)
	}
	if strings.HasSuffix(f.rows[2].lines[0], " ") || f.rows[2].n != 2 {
		t.Errorf("worded row = %+v", f.rows[2].lines)
	}
	if f.rows[3].n != 2 || f.rows[3].lines[0] == "" {
		t.Errorf("unbreakable row = %+v", f.rows[3].lines)
	}
	// feedFrame already refused any ink crossing the pane; the tail is ellipsized.
	if got := inkJoined(tr); !strings.Contains(got, "\u2026") {
		t.Errorf("no ellipsis on the overflowing rows:\n%s", got)
	}
}

// Overflowing rows crawl; a new event brings the crawl back to the top and holds.
// A row that holds still draws at full strength, the newest event on the column's top
// edge above all, whether the list fits or is waiting to crawl. Only a moving row fades.
func TestFeedRestingRowsDrawAtFullStrength(t *testing.T) {
	t.Parallel()
	now := panetest.Now()
	var long []state.Event
	for i := 0; i < 40; i++ {
		long = append(long, state.Event{Key: strconv.Itoa(i), Text: "ROW" + strconv.Itoa(i),
			At: now.Add(-time.Hour), Count: 1})
	}
	for name, tc := range map[string]struct {
		items []state.Event
		rect  render.Rect
	}{
		"fits":      {long[:2], render.Rect{W: 300, H: 400}},
		"overflows": {long, render.Rect{W: 300, H: 200}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			evs := state.Events{Seq: 1, Items: tc.items}
			_, tr := feedFrame(t, evs, tc.rect)
			sans, mono := panetest.Fonts(t)
			frame := panetest.Frame(t, NewEventFeed("feed", sans, mono), tc.rect,
				freshView(&state.Snapshot{Events: evs}), 0.1)
			peak := func(text string) int {
				best := -1
				for _, tx := range tr.Texts {
					if tx.S != text {
						continue
					}
					for y := tx.Y; y < tx.Y+tx.H; y++ {
						for x := tx.X; x < tx.X+tx.W; x++ {
							best = max(best, int(frame[(y*640+x)*4]))
						}
					}
				}
				if best < 0 {
					t.Fatalf("%q was not drawn", text)
				}
				return best
			}
			if head, next := peak("ROW0"), peak("ROW1"); head < next-8 {
				t.Errorf("the newest row peaks at %d against %d for the row below it", head, next)
			}
		})
	}
}

// An overflowing feed shows the newest rows whole from the top of the column, with
// the rest counted on the last line; it never crawls, so there is no hole under the
// title. A list that fits shows every row and no count.
func TestFeedShowsWhatFitsAndCountsTheRest(t *testing.T) {
	t.Parallel()
	var items []state.Event
	for i := 0; i < 40; i++ {
		items = append(items, state.Event{Key: strconv.Itoa(i), Text: "E" + strconv.Itoa(i), At: panetest.Now(), Count: 1})
	}
	f, _ := feedFrame(t, state.Events{Seq: 1, Items: items}, render.Rect{W: 300, H: 400})
	f.Update(5, freshView(&state.Snapshot{Events: state.Events{Seq: 1, Items: items}})) // the arrival has settled
	tr := drawFeed(t, f, render.Rect{W: 300, H: 400})
	joined := inkJoined(tr)
	if !strings.Contains(joined, "E0\n") || strings.Contains(joined, "E39\n") {
		t.Fatalf("the newest rows show and the oldest do not:\n%s", joined)
	}
	if !strings.Contains(joined, "EARLIER") {
		t.Fatalf("the rows that do not fit are not counted:\n%s", joined)
	}
	bodyTop := f.R.Y + f.Pad()/2 + f.Sans.Atlas(panetest.Theme().TypeScale.Title).LineHeight + f.Pad()/4
	for _, tx := range tr.Texts {
		if tx.S == "E0" && tx.Y > bodyTop+f.textAtlas().LineHeight {
			t.Errorf("the newest row sits at %d, under the title at %d: a hole", tx.Y, bodyTop)
		}
	}
	still, _ := feedFrame(t, state.Events{Seq: 1, Items: items[:2]}, render.Rect{W: 300, H: 400})
	still.Update(5, freshView(&state.Snapshot{Events: state.Events{Seq: 1, Items: items[:2]}}))
	if j := inkJoined(drawFeed(t, still, render.Rect{W: 300, H: 400})); !strings.Contains(j, "E0\n") || !strings.Contains(j, "E1\n") || strings.Contains(j, "EARLIER") {
		t.Fatalf("a list that fits shows every row and no count:\n%s", j)
	}
}
