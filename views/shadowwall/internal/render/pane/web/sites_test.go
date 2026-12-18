package web

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func frame(t *testing.T, s *Sites, r render.Rect) string {
	t.Helper()
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	s.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("web pane broke ink integrity: %v", v)
	}
	var b strings.Builder
	for _, tx := range tr.Texts {
		b.WriteString(tx.S + "\n")
	}
	return b.String()
}

// The pane shows one site at a time with the feed's own numbers, counts its place, and
// an errored site reads as unavailable, never as zeros.
func TestSitesOneAtATime(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	s := NewSites("web", sans, mono)
	s.SetDisplay(sans)
	r := render.Rect{W: 560, H: 620}
	s.Layout(r, panetest.Theme())
	snap := &state.Snapshot{Web: state.Web{Sites: []state.WebSite{
		{ID: "shop", Name: "SITE-A", OK: true, Views24h: 168, ViewsToday: 62, Views7d: 990, Uniques7d: 720, TopPath: "/", TopPathViews: 88},
		{ID: "site-d", Name: "SITE-D", OK: true, Views24h: 19, TopPath: "/gallery", TopPathViews: 7},
		{ID: "site-f", Name: "SITE-F", Err: "endpoint down"},
	}, Geo: state.WebGeo{OK: true, TopCountries: []state.WebCountry{{Country: "US", PageViews: 210}}}},
		Fresh: panetest.Fresh()}
	s.Update(2, panetest.View(snap))
	got := frame(t, s, r)
	for _, want := range []string{"SITE-A", "168", "62", "990 / 720", "US 210", "1 OF 3"} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q on the first site:\n%s", want, got)
		}
	}
	if strings.Contains(got, "SITE-D\n") {
		t.Errorf("two sites at once:\n%s", got)
	}
	// Two holds and two slides on: the third site, whose feed is down.
	for i := 0; i < 4; i++ {
		s.Update(siteHold+siteSlide+0.1, panetest.View(snap))
	}
	got = frame(t, s, r)
	if !strings.Contains(got, "SITE-F\n") || !strings.Contains(got, "UNAVAILABLE\n") ||
		strings.Contains(got, "19\n") || strings.Contains(got, "168\n") || strings.Contains(got, "3 OF 3\n") == false {
		t.Errorf("the errored site reads unavailable, with no number of its own:\n%s", got)
	}
}

// A site marked Shared joins the page before it (two blocks on one page, counted as one
// page), a site with no visit feed says so instead of showing numbers, and no page
// shows a site's numbers under another's name.
func TestSharedPageAndNoFeed(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	s := NewSites("web", sans, mono)
	s.SetDisplay(sans)
	r := render.Rect{W: 560, H: 620}
	s.Layout(r, panetest.Theme())
	snap := &state.Snapshot{Web: state.Web{Sites: []state.WebSite{
		{ID: "site-c", Name: "SITE-C", NoFeed: true},
		{ID: "site-d", Name: "SITE-D", OK: true, Views24h: 19},
		{ID: "site-e", Name: "SITE-E", OK: true, Views24h: 3, Shared: true},
	}}, Fresh: panetest.Fresh()}
	s.Update(2, panetest.View(snap))
	got := frame(t, s, r)
	for _, want := range []string{"1 OF 2", "NO FEED"} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	s.Update(siteHold+siteSlide+0.1, panetest.View(snap))
	s.Update(siteSlide+1, panetest.View(snap))
	got = frame(t, s, r)
	for _, want := range []string{"SITE-D", "SITE-E", "19", "3", "2 OF 2"} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q on the shared page:\n%s", want, got)
		}
	}
}
