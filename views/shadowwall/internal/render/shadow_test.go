package render

import "testing"

// The pane's shadow falls on the room around it and never under it: the glass is
// translucent, so anything drawn under it would show through. Measured on the
// software canvas over a flat gray room. Serial: the allocation count needs it.
func TestShadowAroundStaysOutside(t *testing.T) {
	room := Color{120, 120, 120, 255}
	c := newSoftCanvas(200, 160)
	c.Clear(room)
	r := Rect{X: 50, Y: 40, W: 100, H: 80}
	const radius, spread = 18, 18
	ShadowAround(c, r, radius, spread, 0.55, 0)

	// Under the glass: the middle, the straight edges' inside, and inside the arc.
	inside := []struct{ x, y int }{
		{r.X + r.W/2, r.Y + r.H/2}, {r.X, r.Y + r.H/2}, {r.X + r.W - 1, r.Y + r.H/2},
		{r.X + r.W/2, r.Y}, {r.X + r.W/2, r.Y + r.H - 1},
		{r.X + radius - 1, r.Y + radius - 1}, {r.X + r.W - radius, r.Y + r.H - radius},
	}
	for _, p := range inside {
		if got := c.PixelAt(p.x, p.y); got != room {
			t.Errorf("shadow reached under the glass at (%d,%d): %v", p.x, p.y, got)
		}
	}
	// Beside it, and in the corner notch outside the arc: shadow.
	outside := []struct{ x, y int }{
		{r.X - 1, r.Y + r.H/2}, {r.X + r.W, r.Y + r.H/2}, {r.X + r.W/2, r.Y - 1}, {r.X + r.W/2, r.Y + r.H},
		{r.X, r.Y}, {r.X + r.W - 1, r.Y + r.H - 1},
	}
	for _, p := range outside {
		if got := c.PixelAt(p.x, p.y); got.R >= room.R {
			t.Errorf("no shadow beside the pane at (%d,%d): %v", p.x, p.y, got)
		}
	}
	// It fades: the far edge of the spread is lighter than the rim, on a side and at a
	// corner alike.
	if near, far := c.PixelAt(r.X-1, r.Y+r.H/2), c.PixelAt(r.X-spread+1, r.Y+r.H/2); far.R <= near.R {
		t.Errorf("the side shadow does not fade outward: rim %v, far %v", near, far)
	}
	if near, far := c.PixelAt(r.X+2, r.Y+2), c.PixelAt(r.X-spread+2, r.Y-spread+2); far.R <= near.R {
		t.Errorf("the corner shadow does not fade outward: near %v, far %v", near, far)
	}
	allocs := testing.AllocsPerRun(50, func() { ShadowAround(c, r, radius, spread, 0.55, 0) })
	if allocs != 0 {
		t.Fatalf("ShadowAround allocates: %v per call", allocs)
	}
	// A light to the left: the left side is lit, the right side carries the shadow.
	c.Clear(room)
	ShadowAround(c, r, radius, spread, 0.55, -1)
	if l, rr := c.PixelAt(r.X-2, r.Y+r.H/2), c.PixelAt(r.X+r.W+1, r.Y+r.H/2); l.R <= rr.R {
		t.Errorf("with the light on the left the shadow should lean right: left %v, right %v", l, rr)
	}
}
