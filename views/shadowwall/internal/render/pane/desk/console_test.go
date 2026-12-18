package desk

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func marketView(m state.Market, fresh state.Freshness) state.View {
	return panetest.View(&state.Snapshot{Market: m, Fresh: fresh})
}

func sample(dir string) state.Market {
	return state.Market{
		Quotes: []state.MarketQuote{
			{Symbol: "BTC", Price: 59711.2, Change24h: 1.2, ChangeKnown: true},
			{Symbol: "ZEC", Price: 718.6, Change24h: -3.4, ChangeKnown: true},
		},
		Read: state.MarketRead{Known: true, AgeS: 600, Dir: dir, P: 0.55, PKnown: true, HorizonH: 6,
			Targets: []float64{58900, 57800},
			Tiers:   []state.MarketTier{{Label: "W", Dir: "down", Higher: true}, {Label: "4h", Dir: "up"}}},
	}
}

// slot is the pane's place on the wall (5 of 24 columns, 20 of 48 rows).
// (panetest frames are 640x400, so the slot is cut to the frame's height.)
var slot = render.Rect{X: 0, Y: 0, W: 378, H: 400}

func TestConsoleShowsPricesAndTheCallInItsDirection(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	c := NewConsole("desk", sans, mono)
	up := panetest.Frame(t, c, slot, marketView(sample("up"), panetest.Fresh()), 10)
	down := panetest.Frame(t, c, slot, marketView(sample("down"), panetest.Fresh()), 10)
	if panetest.Diff(up, down) == 0 {
		t.Fatal("the call's direction is invisible")
	}
	if !panetest.HasColor(up, panetest.Theme().Active, 6) {
		t.Fatal("an up call is not in the active color")
	}
	if !panetest.HasColor(down, panetest.Theme().Notable, 6) {
		t.Fatal("a down call is not in the notable (amber) color")
	}
	if !panetest.HasColor(up, panetest.Theme().Hero, 6) {
		t.Fatal("the prices are not in the hero white")
	}
	none := panetest.Frame(t, c, slot, marketView(state.Market{}, panetest.Fresh()), 10)
	if panetest.Diff(up, none) == 0 {
		t.Fatal("no data looks like data")
	}
}

func TestConsoleStaleDims(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	c := NewConsole("desk", sans, mono)
	live := panetest.Frame(t, c, slot, marketView(sample("down"), panetest.Fresh()), 10)
	stale := panetest.Frame(t, c, slot, marketView(sample("down"), panetest.Aged(90*time.Second)), 10)
	if panetest.Diff(live, stale) == 0 {
		t.Fatal("stale frame identical")
	}
	if panetest.MaxLum(stale) >= panetest.MaxLum(live) {
		t.Fatal("stale content not dimmed")
	}
}

func TestAppendPriceGroupsAndRounds(t *testing.T) {
	var scratch [32]byte
	for v, want := range map[float64]string{59711.2: "59,711", 1234.56: "1,234.6", 718.6: "718.60",
		0.5: "0.50", 123456789: "123,456,789"} {
		if got := string(appendPrice(nil, scratch[:], v)); got != want {
			t.Errorf("appendPrice(%v) = %q, want %q", v, got, want)
		}
	}
	if got := string(appendHorizon(nil, 6)); got != "6H" {
		t.Errorf("6 h = %q", got)
	}
	if got := string(appendHorizon(nil, 72)); got != "3D" {
		t.Errorf("72 h = %q", got)
	}
}

func TestDrawDoesNotAllocate(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	c := NewConsole("desk", sans, mono)
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: slot.W, Height: slot.H}); err != nil {
		t.Fatal(err)
	}
	c.Layout(slot, panetest.Theme())
	view := marketView(sample("down"), panetest.Fresh())
	c.Update(10, view)
	c.Draw(mb.Canvas()) // warm the faces and buffers
	upd := testing.AllocsPerRun(50, func() { c.Update(10, view) })
	draw := testing.AllocsPerRun(50, func() { c.Draw(mb.Canvas()) })
	if upd != 0 || draw != 0 {
		t.Fatalf("frame allocates: update %v + draw %v (want 0)", upd, draw)
	}
}

// Desk's own state going stale (domain "desk": its health answer and mirror) is named on the
// pane's title row in the stale label's warn tone, with its age, while the desk's live
// prices stay bright: the operator saw only "1 STALE" on the rail on 2026-11-25.
func TestConsoleNamesDeskStateStale(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	th := panetest.Theme()
	f := panetest.Fresh()
	f.Desk.LastOK = panetest.Now().Add(-41 * time.Minute)
	f.Desk.LastError = "deskmon: /var/lib/mg3/desk/mirror: unavailable: no such file"
	c := NewConsole("desk", sans, mono)
	c.Layout(slot, th)
	c.Update(10, marketView(sample("down"), f))
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: slot.W, Height: slot.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(th.Background)
	c.Draw(tr)
	named := false
	for _, tx := range tr.Texts {
		if tx.S == "STALE · 41m" && tx.Y < c.TitleBottom(slot) {
			named = true
		}
	}
	if !named {
		t.Fatalf("the stale Desk state is not named on the title row: %+v", tr.Texts)
	}
	pix := mb.RGBA()
	if !panetest.HasColor(pix, th.Warn, 3) {
		t.Error("the stale label is not in the warn tone")
	}
	if !panetest.HasColor(pix, th.Hero, 6) {
		t.Error("the live prices dimmed with Desk's state")
	}
}
