package chrome

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Round 4's per-third tint rule, hardened in round 10: the three
// identity tints (SYS cool, card-a warm-amber, card-b cool-silver) must be
// three-way distinguishable — every pair separated, not just two of the
// three. A two-way check can hide a collision between the two untested
// thirds.
func TestHeaderTintsThreeWay(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: 660, Height: 150}); err != nil {
		t.Fatal(err)
	}
	h.Layout(render.Rect{X: 0, Y: 0, W: 660, H: 150}, panetest.Theme())
	// Every third carries a measure, so the means compare the tints and not one
	// third's accent digits against another's em dash.
	h.Update(10, freshView(&state.Snapshot{
		System: state.SystemVitals{CPUPct: 23, Load1: 4.2, MemUsed: 41 << 30, MemTotal: 64 << 30, CPUTempC: 55},
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", TempC: 61, PowerW: 214},
			{ID: "card-b", TempC: 47, PowerW: 96},
		}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Model: "model-a-q5", TokPerSec: 47.6, HasPace: true},
			{ID: "card-b", Model: "model-b-q4", TokPerSec: 30.2, HasPace: true},
		}},
	}))
	mb.Canvas().Clear(panetest.Theme().Background)
	h.Draw(mb.Canvas())
	pix := mb.RGBA()

	// Mean warm-spread (R-B) of bright text pixels per third — a scalar
	// per third is not enough (two thirds could share it), so also
	// compare the actual mean RGB triples pairwise.
	type rgb struct{ r, g, b float64 }
	mean := func(x0, x1 int) rgb {
		tot := rgb{}
		n := 0
		for y := 0; y < 150; y++ {
			for x := x0; x < x1; x++ {
				i := (y*660 + x) * 4
				l := 0.2126*float64(pix[i]) + 0.7152*float64(pix[i+1]) + 0.0722*float64(pix[i+2])
				if l < 100 {
					continue
				}
				tot.r += float64(pix[i])
				tot.g += float64(pix[i+1])
				tot.b += float64(pix[i+2])
				n++
			}
		}
		if n == 0 {
			return tot
		}
		tot.r /= float64(n)
		tot.g /= float64(n)
		tot.b /= float64(n)
		return tot
	}
	t0, t1, t2 := h.thirdRect(0), h.thirdRect(1), h.thirdRect(2)
	sys, gpu5, gpu4 := mean(t0.X, t0.X+t0.W), mean(t1.X, t1.X+t1.W), mean(t2.X, t2.X+t2.W)
	dist := func(a, b rgb) float64 {
		dr, dg, db := a.r-b.r, a.g-b.g, a.b-b.b
		return dr*dr + dg*dg + db*db
	}
	pairs := []struct {
		name string
		a, b rgb
	}{
		{"SYS vs card-a", sys, gpu5},
		{"SYS vs card-b", sys, gpu4},
		{"card-a vs card-b", gpu5, gpu4},
	}
	for _, p := range pairs {
		if d := dist(p.a, p.b); d < 30*30 {
			t.Errorf("tints not three-way distinct: %s distance %.1f < 30", p.name, d)
		}
	}
}
