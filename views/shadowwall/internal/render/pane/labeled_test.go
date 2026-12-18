package pane_test

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
)

// Round 4 hard rule: no unlabeled graphic at 3 m — every bar/meter/gauge
// carries a legible label and its current value beside the stroke.
func TestDrawLabeledMeterLabelAndValue(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	b := pane.NewBase(sans, mono)
	th := panetest.Theme()
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: 320, Height: 80}); err != nil {
		t.Fatal(err)
	}
	c := mb.Canvas()
	c.Clear(th.Background)
	r := render.Rect{X: 10, Y: 20, W: 260, H: 16}
	b.Layout(r, th)
	b.DrawLabeledMeter(c, r, "QUEUE", []byte("2\u00d7/8"), 0.25, th.Active, nil)

	// Label row above the bar must carry text; the bar row must be a
	// thick stroke; the value must sit beside the label.
	labelRow := countLit(mb.RGBA(), 320, render.Rect{X: 10, Y: 12, W: 260, H: 30})
	barRow := countLit(mb.RGBA(), 320, render.Rect{X: 10, Y: 44, W: 260, H: 30})
	if labelRow < 30 {
		t.Fatalf("labeled meter missing label/value text (only %d lit px)", labelRow)
	}
	if barRow < 100 {
		t.Fatalf("meter stroke too thin to read (%d lit px)", barRow)
	}
	// The value half of the label row (right side) must be non-empty.
	valueSide := countLit(mb.RGBA(), 320, render.Rect{X: 160, Y: 12, W: 110, H: 30})
	if valueSide == 0 {
		t.Fatal("meter value missing beside its label")
	}
}

// countLit counts non-background pixels in a region.
func countLit(pix []byte, w int, r render.Rect) int {
	n := 0
	for y := r.Y; y < r.Y+r.H; y++ {
		for x := r.X; x < r.X+r.W; x++ {
			i := (y*w + x) * 4
			if pix[i] > 30 || pix[i+1] > 30 || pix[i+2] > 30 {
				n++
			}
		}
	}
	return n
}
