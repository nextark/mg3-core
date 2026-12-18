package chrome

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A band of the accent crosses the new row once as it arrives: the head row's line is
// brighter mid-scan than at rest, and the rows below it are untouched.
func TestFeedScanCrossesTheNewRow(t *testing.T) {
	t.Parallel()
	r := render.Rect{W: 560, H: 400}
	items := []state.Event{
		{Key: "a", Text: "NEW", At: panetest.Now(), Count: 1},
		{Key: "b", Text: "OLD", At: panetest.Now().Add(-60e9), Count: 1},
	}
	lum := func(f *EventFeed, y0, y1 int) float64 {
		mb := render.NewMemoryBackend()
		if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
			t.Fatal(err)
		}
		mb.Canvas().Clear(panetest.Theme().Background)
		f.Draw(mb.Canvas())
		px := mb.RGBA()
		sum := 0.0
		for y := y0; y < y1; y++ {
			for x := 120; x < r.W-20; x++ {
				i := (y*r.W + x) * 4
				sum += 0.2126*float64(px[i]) + 0.7152*float64(px[i+1]) + 0.0722*float64(px[i+2])
			}
		}
		return sum
	}
	f, _ := feedFrame(t, state.Events{Seq: 1, Items: items}, r)
	view := freshView(&state.Snapshot{Events: state.Events{Seq: 2, Items: items}})
	f.Update(0.01, view) // the arrival
	f.Update(0.3, view)  // mid-scan
	top := f.R.Y + f.Pad()/2 + f.Sans.Atlas(panetest.Theme().TypeScale.Title).LineHeight + f.Pad()/4
	rowH := f.textAtlas().LineHeight
	mid := lum(f, top, top+rowH)
	f.Update(2, view) // at rest
	rest := lum(f, top, top+rowH)
	if mid <= rest {
		t.Fatalf("the scan does not brighten the new row: mid %.0f, rest %.0f", mid, rest)
	}
}
