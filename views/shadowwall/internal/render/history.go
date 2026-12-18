package render

// History is a bounded metric history with an area-spark draw: scrolling
// tail, gradient fill under the curve and a glowing tip (DESIGN §0
// "scrolling sparkline tails"). Fixed ring — the draw path never allocates.
type History struct {
	vals [HistPoints]float64
	n    int
	lo   float64 // rolling min/max for the draw scale
	hi   float64
	init bool
	// ZeroFloor pins the scale's floor at zero: a rate's tail, where a steady value is
	// a steady height and not a line on the floor.
	ZeroFloor bool
}

// HistPoints is the retained sample window of a History.
const HistPoints = 48

// Push appends a sample, dropping the oldest.
func (h *History) Push(v float64) {
	if h.n < HistPoints {
		h.vals[h.n] = v
		h.n++
	} else {
		copy(h.vals[:], h.vals[1:])
		h.vals[HistPoints-1] = v
	}
	if !h.init {
		h.lo, h.hi, h.init = v, v, true
	}
	if h.ZeroFloor {
		h.lo = 0
	}
	// Gentle rolling scale with headroom, so tails breathe without jumps.
	if v < h.lo {
		h.lo = v
	}
	if v > h.hi {
		h.hi = v
	}
	span := h.hi - h.lo
	if !h.ZeroFloor {
		h.lo += span * 0.002
	}
	h.hi -= span * 0.002
	if h.hi-h.lo < 1e-9 {
		h.hi = h.lo + 1
	}
}

// Len returns the number of retained samples.
func (h *History) Len() int { return h.n }

// At returns sample i where 0 is the oldest retained.
func (h *History) At(i int) float64 {
	if i < 0 || i >= h.n {
		return 0
	}
	return h.vals[i]
}

// yAt maps sample i to a pixel row inside r (top value → top row).
func (h *History) yAt(i int, r Rect, span float64) int {
	t := (h.vals[i] - h.lo) / span
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	return r.Y + r.H - 1 - int(t*float64(r.H-2))
}

// tailStep is a tail's column width in px: every primitive is a draw call on the GPU
// backend, so a tail is drawn in as few columns as still read as a curve at 3 m.
// tailGlow is how far the light under the curve reaches down before it is gone: the
// tail is a bright line with a glow beneath it, never a slab, however high it runs.
const (
	tailStep = 4
	tailGlow = 18
)

// tailDot is the dot at a tail's tip, in px.
const tailDot = 7

// DrawArea renders the tail inside r: one gradient per column, bright at the curve
// and fading to nothing tailGlow px below it, so the edge is the trend line; and a dot
// at the newest sample when tip (a disc sprite) is given. col is the semantic series
// color (already toned by the pane).
func (h *History) DrawArea(c Canvas, r Rect, col Color, tip *Sprite) {
	if h.n < 2 || r.Empty() {
		return
	}
	span := h.hi - h.lo
	if span < 1e-9 {
		span = 1
	}
	edge := Color{R: col.R, G: col.G, B: col.B, A: 150}
	fade := Color{R: col.R, G: col.G, B: col.B, A: 0}
	for x := 0; x < r.W; x += tailStep {
		// Linear interpolation across the sample window.
		f := float64(x) * float64(h.n-1) / float64(r.W-1)
		i0 := int(f)
		if i0 >= h.n-1 {
			i0 = h.n - 2
		}
		t := f - float64(i0)
		y0, y1 := h.yAt(i0, r, span), h.yAt(i0+1, r, span)
		y := y0 + int(float64(y1-y0)*t)
		w := tailStep
		if x+w > r.W {
			w = r.W - x
		}
		if hgt := min(r.Y+r.H-(y-1), tailGlow); hgt > 0 {
			c.FillGradient(Rect{X: r.X + x, Y: y - 1, W: w, H: hgt}, edge, fade)
		}
	}
	if tip != nil {
		ty := h.yAt(h.n-1, r, span)
		c.BlitSpriteTint(tip, Rect{X: r.X + r.W - tailDot/2 - 1, Y: ty - tailDot/2, W: tailDot, H: tailDot},
			float64(col.A)/255, col)
	}
}
