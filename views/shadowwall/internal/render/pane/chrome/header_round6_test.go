package chrome

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func round6View() state.View {
	return panetest.View(&state.Snapshot{
		System: state.SystemVitals{CPUPct: 23, MemUsed: 41 << 30, MemTotal: 64 << 30,
			CPUTempC: 55, CPUTempName: "TCTL"},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", TempC: 54, PowerW: 214, TokPerSec: 47.6, HasModel: true},
			{ID: "card-b", TempC: 47, PowerW: 96, HasModel: false},
		}},
		Fresh: panetest.Fresh(),
	})
}

func drawHeader(t *testing.T, view state.View) (*Header, []byte) {
	t.Helper()
	sans, mono := panetest.Fonts(t)
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: 660, Height: 150}); err != nil {
		t.Fatal(err)
	}
	h.Layout(render.Rect{X: 0, Y: 0, W: 660, H: 150}, panetest.Theme())
	h.Update(10, view)
	mb.Canvas().Clear(panetest.Theme().Background)
	h.Draw(mb.Canvas())
	return h, mb.RGBA()
}

// Every instrument draws in its own slot, its tail included.
func TestHeaderThirdsCarryTheirInstruments(t *testing.T) {
	t.Parallel()
	h, pix := drawHeader(t, round6View())
	for i := 0; i < 3; i++ {
		tr := h.thirdRect(i)
		lit := 0
		for y := tr.Y + 8; y < tr.Y+tr.H-8; y++ {
			for x := tr.X + 8; x < tr.X+tr.W-8; x++ {
				o := (y*660 + x) * 4
				if pix[o] > 90 || pix[o+1] > 90 || pix[o+2] > 90 {
					lit++
				}
			}
		}
		if lit < 200 {
			t.Errorf("third %d nearly empty (%d lit px)", i, lit)
		}
	}
	if v := trackValue(state.GPUCard{UtilPct: 47}); v != 47 {
		t.Errorf("a GPU tail tracks its load, got %v", v)
	}
	// The slots take the whole rail: there is no clock block.
	if end := h.thirdRect(2); end.X+end.W > h.R.W || h.R.W-(end.X+end.W) >= 3 {
		t.Errorf("thirds do not take the rail: %+v of %d", end, h.R.W)
	}
}

// barRun reports the first bar-like horizontal run: >=150 px of pixels
// that differ from the rail plane (the header's own solid surface). A
// real meter bar is a wide, distinctly colored band; glyph runs and the
// sanctioned tracking histograms never make one. Returns (0,0) when no
// bar-like run exists. Scan band: below the top edge highlight, above
// the histogram strip zone (those are design elements, not bars).
func barRun(pix []byte, W, H int, rail render.Color) (row, run int) {
	nearRail := func(x, y int) bool {
		o := (y*W + x) * 4
		for _, ch := range []struct{ p, r uint8 }{
			{pix[o], rail.R}, {pix[o+1], rail.G}, {pix[o+2], rail.B},
		} {
			d := int(ch.p) - int(ch.r)
			if d > 40 || d < -40 {
				return false
			}
		}
		return true
	}
	for y := 6; y < H-28; y++ { // below edge highlight, above histogram zone
		n := 0
		for x := 0; x < W; x++ {
			if !nearRail(x, y) {
				n++
				if n >= 150 {
					return y, n
				}
			} else {
				n = 0
			}
		}
	}
	return 0, 0
}

// Round 6: the horizontal bar is gone — labels, big dot-values and the
// tracking histograms only. The detector must catch a real bar (proved
// by injection) while passing the rail plane and its design elements.
func TestHeaderNoBars(t *testing.T) {
	th := panetest.Theme()
	rail := railFill(th)
	const W, H = 660, 150
	_, pix := drawHeader(t, round6View())

	if row, run := barRun(pix, W, H, rail); run != 0 {
		t.Fatalf("bar-like run (%d px) at row %d — bars are banned from the header", run, row)
	}

	// Non-vacuity: a synthetic bar (bright 160 px band) must be caught.
	mutated := append([]byte(nil), pix...)
	for y := 60; y < 70; y++ {
		for x := 100; x < 260; x++ {
			o := (y*W + x) * 4
			mutated[o], mutated[o+1], mutated[o+2] = 200, 200, 200
		}
	}
	if _, run := barRun(mutated, W, H, rail); run == 0 {
		t.Fatal("barRun missed an injected bar — detector is vacuous")
	}
}

// Round 6: fit-to-width must not tax the frame — Header.Update+Draw stay
// zero-alloc in steady state (PLAN.md draw-path budget). fitValue uses a
// cached size order precisely so this holds.
func TestHeaderDrawPathAllocsZero(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: 660, Height: 150}); err != nil {
		t.Fatal(err)
	}
	h.Layout(render.Rect{X: 0, Y: 0, W: 660, H: 150}, panetest.Theme())
	view := round6View()
	h.Update(10, view) // settle tweens before measuring

	upd := testing.AllocsPerRun(100, func() {
		h.Update(10, view)
	})
	draw := testing.AllocsPerRun(100, func() {
		h.Draw(mb.Canvas())
	})
	if upd != 0 || draw != 0 {
		t.Fatalf("header frame allocates: update %v + draw %v per frame (want 0)", upd, draw)
	}
}
