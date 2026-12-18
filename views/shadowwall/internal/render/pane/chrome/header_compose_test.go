package chrome

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// What each instrument says: the ring holds the load, the numbers line the two
// worth glancing for, the tag what the card has loaded, and the measure the rate of
// what is loaded (the hosts domain's rule), the holder of a card with nothing loaded,
// or an em dash.
func TestHeaderComposeFormat(t *testing.T) {
	t.Parallel()
	view := state.View{Snapshot: &state.Snapshot{
		System: state.SystemVitals{CPUPct: 23, Load1: 4.2, MemUsed: 41 << 30, MemTotal: 64 << 30,
			CPUTempC: 55, CPUTempName: "TCTL"},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", UtilPct: 88, TempC: 54, PowerW: 214},
			{ID: "card-b", UtilPct: 3, TempC: 47, PowerW: 96},
		}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Model: "model-a-q5", Holder: "model-a-q5", Priority: 1, TokPerSec: 47.6, HasPace: true},
			{ID: "card-b", Holder: "worker", Priority: 1, Phase: "active"},
		}},
	}, Now: time.Unix(1_800_000_000, 0)}
	var out [3]headerThird
	composeThirds(view, "card-a", "card-b", &out)

	want := []struct {
		val, ring, tag, word, unit string
		num                        float64
		hasNum                     bool
	}{
		{"41.0G\u00b755\u00b0", "23", "", "", "LOAD", 4.2, true},
		{"54\u00b0\u00b7214W", "88", "MODEL-A-Q5", "", "T/S", 47.6, true},
		{"47\u00b0\u00b796W", "3", "ACTIVE", "WORKER", "", 0, false},
	}
	for i, w := range want {
		if got := string(out[i].Val()); got != w.val {
			t.Errorf("third %d numbers = %q, want %q", i, got, w.val)
		}
		if got := string(out[i].Ring()); got != w.ring {
			t.Errorf("third %d ring = %q, want %q", i, got, w.ring)
		}
		if got := string(out[i].Tag()); got != w.tag {
			t.Errorf("third %d tag = %q, want %q", i, got, w.tag)
		}
		if got := string(out[i].Word()); got != w.word {
			t.Errorf("third %d word = %q, want %q", i, got, w.word)
		}
		if num, ok := out[i].Measure(); num != w.num || ok != w.hasNum || string(out[i].Unit()) != w.unit {
			t.Errorf("third %d measure = %v,%v %q, want %v,%v %q", i, num, ok, out[i].Unit(), w.num, w.hasNum, w.unit)
		}
	}
	if strings.Contains(string(out[0].Val()), "TCTL") {
		t.Errorf("sensor label rendered: %q", out[0].Val())
	}

	// A loaded model with no measured generation of it yet: an em dash, never a
	// rate of some other model that ran on the card.
	view.Hosts.Cards[0].HasPace = false
	composeThirds(view, "card-a", "card-b", &out)
	if got := string(out[1].Word()); got != "\u2014" || out[1].hasNum {
		t.Errorf("no pace: measure = %q,%v, want an em dash", got, out[1].hasNum)
	}
}

// The rail says what each card does: its rate in the biggest face of its third, with
// its unit, what it has loaded beside the label; a held card names its holder. There is
// no clock on it.
func TestRailShowsEachCardsMeasure(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	snap := &state.Snapshot{
		System: state.SystemVitals{CPUPct: 23, Load1: 4.2, MemUsed: 41 << 30, CPUTempC: 55},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", UtilPct: 88, TempC: 54, PowerW: 214},
			{ID: "card-b", UtilPct: 3, TempC: 47, PowerW: 96},
		}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Model: "model-a-q5", TokPerSec: 47.6, HasPace: true},
			{ID: "card-b", Holder: "worker", Priority: 1, Phase: "active"},
		}},
		Fresh: panetest.Fresh(),
	}
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	r := render.Rect{W: 1200, H: 150}
	h.Layout(r, panetest.Theme())
	h.Update(10, panetest.View(snap)) // the measure settles on its value
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	h.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("rail broke ink integrity: %v", v)
	}
	px := map[string]int{}
	var all strings.Builder
	for _, tx := range tr.Texts {
		px[tx.S] = tx.Px
		all.WriteString(tx.S + "\n")
	}
	got := all.String()
	for _, want := range []string{"47.6", "T/S", "MODEL-A-Q5", "WORKER", "ACTIVE", "4.2", "LOAD"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q on the rail:\n%s", want, got)
		}
	}
	if clock := regexp.MustCompile(`^\d\d:\d\d$`); clock.MatchString(got) {
		t.Errorf("a clock on the rail:\n%s", got)
	}
	if px["47.6"] <= px["54\u00b0\u00b7214W"] {
		t.Errorf("the rate (%d px) must read bigger than the numbers pair (%d px)", px["47.6"], px["54\u00b0\u00b7214W"])
	}
}

// The rail is read from across the room (operator 2026-11-25): what each card has
// loaded, a lease's phase and a holder's name stand at the detail tier in the theme's
// text, never the dim text, and so do the labels; the SYS third carries no freshness
// word or count, however many sources are stale (a stale source is named on its pane
// and in the feed); and a BAD alert turns the whole rail's top rule red.
func TestHeaderReadableNoFreshnessAndAlarm(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	r := render.Rect{X: 0, Y: 0, W: 900, H: 150}
	th := panetest.Theme()
	draw := func(snap *state.Snapshot) ([]byte, []render.InkText) {
		h := NewHeader("header", sans, mono, "card-a", "card-b")
		h.Layout(r, th)
		h.Update(10, panetest.View(snap))
		mb := render.NewMemoryBackend()
		if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
			t.Fatal(err)
		}
		tr := render.NewInkTracker(mb.Canvas())
		mb.Canvas().Clear(th.Background)
		h.Draw(tr)
		return mb.RGBA(), tr.Texts
	}
	fresh := func() state.Freshness {
		f := panetest.Fresh()
		for _, d := range []*state.DomainFreshness{&f.Web, &f.Recent, &f.Hosts, &f.Queue, &f.Inquiries, &f.Inbox} {
			d.LastOK = panetest.Now()
		}
		return f
	}
	cards := func(f state.Freshness) *state.Snapshot {
		return &state.Snapshot{
			GPU: state.GPUStats{Cards: []state.GPUCard{{ID: "card-a", TempC: 54, PowerW: 214}, {ID: "card-b", TempC: 47, PowerW: 96}}},
			Hosts: state.HostRoster{Cards: []state.HostCard{
				{ID: "card-a", Model: "model-a-q5", TokPerSec: 47.6, HasPace: true},
				{ID: "card-b", Holder: "worker", Priority: 1, Phase: "active"},
			}},
			Fresh: f,
		}
	}
	aged := fresh()
	aged.Web.LastOK = panetest.Now().Add(-time.Hour)
	aged.Desk.LastError = "deskmon: /var/lib/mg3/desk/mirror: unavailable: no such file"
	for name, snap := range map[string]*state.Snapshot{
		"all fresh": cards(fresh()), "two stale": cards(aged), "nothing published": {},
	} {
		_, texts := draw(snap)
		for _, tx := range texts {
			if strings.Contains(tx.S, "STALE") || tx.S == "LIVE" || tx.S == "AWAKENING" {
				t.Errorf("%s: a freshness word on the rail: %q", name, tx.S)
			}
		}
	}

	pix, texts := draw(cards(aged))
	inText := func(tx render.InkText) bool {
		for y := tx.Y; y < tx.Y+tx.H && y < r.H; y++ {
			for x := tx.X; x < tx.X+tx.W && x < r.W; x++ {
				i := (y*r.W + x) * 4
				if pix[i] == th.Text.R && pix[i+1] == th.Text.G && pix[i+2] == th.Text.B {
					return true
				}
			}
		}
		return false
	}
	// The 900px rail clips the loaded-model tag beside the wider "card-a" label
	// (ellipsized truncation is designed behavior; the full tag string is
	// asserted in TestHeaderComposeFormat). What must still read at the detail
	// tier: the holder, the phase, the rate and the labels.
	read := map[string]bool{"WORKER": true, "ACTIVE": true}
	for _, tx := range texts {
		switch {
		case read[tx.S]:
			delete(read, tx.S)
			if tx.Px < th.TypeScale.Detail {
				t.Errorf("%q at %d px, under the detail tier (%d)", tx.S, tx.Px, th.TypeScale.Detail)
			}
			if !inText(tx) {
				t.Errorf("%q not in the theme's text", tx.S)
			}
		case strings.HasPrefix(tx.S, "MODEL-A"): // the loaded-model tag (clipped to its space)
			if tx.Px < th.TypeScale.Detail {
				t.Errorf("%q at %d px, under the detail tier (%d)", tx.S, tx.Px, th.TypeScale.Detail)
			}
			if !inText(tx) {
				t.Errorf("%q not in the theme's text", tx.S)
			}
		case tx.S == "S" || tx.S == "Y" || tx.S == "9": // the spaced labels draw a glyph at a time
			if tx.Px < th.TypeScale.Detail {
				t.Errorf("label glyph %q at %d px, under the detail tier", tx.S, tx.Px)
			}
		}
	}
	for s := range read {
		t.Errorf("%q not drawn", s)
	}

	rule := func(pix []byte) (r, g, b uint8) {
		i := (2*900 + 450) * 4
		return pix[i], pix[i+1], pix[i+2]
	}
	calm, _ := draw(&state.Snapshot{Fresh: fresh(), Alerts: state.Alerts{Items: []state.Alert{{Severity: state.SeverityWarn}}}})
	alarm, _ := draw(&state.Snapshot{Fresh: fresh(), Alerts: state.Alerts{Items: []state.Alert{{Severity: state.SeverityBad}}}})
	if cr, cg, cb := rule(alarm); cr != th.Crit.R || cg != th.Crit.G || cb != th.Crit.B {
		t.Errorf("BAD alert rule = %d,%d,%d, want crit", cr, cg, cb)
	}
	if cr, _, _ := rule(calm); cr == th.Crit.R {
		t.Error("a WARN alert must not raise the red rule")
	}
}

// Per-third tints must read visibly cool or warm from across the room.
func TestHeaderTintDifferentiation(t *testing.T) {
	t.Parallel()
	h, pix := drawHeader(t, panetest.View(&state.Snapshot{
		System: state.SystemVitals{CPUPct: 23, MemUsed: 41 << 30, MemTotal: 64 << 30, CPUTempC: 55},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", TempC: 61, PowerW: 214},
			{ID: "card-b", TempC: 47, PowerW: 96},
		}},
		Fresh: panetest.Fresh(),
	}))
	warm := func(r render.Rect) float64 {
		tot, n := 0.0, 0
		for y := r.Y; y < r.Y+r.H; y++ {
			for x := r.X; x < r.X+r.W; x++ {
				i := (y*660 + x) * 4
				if 0.2126*float64(pix[i])+0.7152*float64(pix[i+1])+0.0722*float64(pix[i+2]) < 100 {
					continue
				}
				tot += float64(int(pix[i]) - int(pix[i+2]))
				n++
			}
		}
		if n == 0 {
			return 0
		}
		return tot / float64(n)
	}
	sys, gpu := warm(h.thirdRect(0)), warm(h.thirdRect(1))
	if gpu-sys < 20 {
		t.Fatalf("tints sub-perceptual: sys R-B %.1f, card-a R-B %.1f", sys, gpu)
	}
}
