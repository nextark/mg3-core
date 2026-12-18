package render

import (
	"math"
	"sync"
	"unicode/utf8"
)

// DESIGN §0 visual primitives: panel material (rounded fills, hairline
// strokes, corner brackets), instruments (bar meters, LEDs, area history),
// and motion accents (sheen sweeps, scan sweeps, marching dashes, glow
// text). All are Canvas-level helpers — both backends render them
// identically — and all are allocation-free on the draw path.

// FillRoundRect fills r with rounded corners (radius clamped to half the
// smaller side).
func FillRoundRect(c Canvas, r Rect, radius int, col Color) {
	if r.Empty() {
		return
	}
	if radius < 0 {
		radius = 0
	}
	if radius > r.W/2 {
		radius = r.W / 2
	}
	if radius > r.H/2 {
		radius = r.H / 2
	}
	mid := r.H - 2*radius
	if mid > 0 {
		c.FillRect(Rect{X: r.X, Y: r.Y + radius, W: r.W, H: mid}, col)
	}
	for dy := 0; dy < radius; dy++ {
		ins := int(cornerInset(radius, dy))
		w := r.W - 2*ins
		if w <= 0 {
			continue
		}
		c.FillRect(Rect{X: r.X + ins, Y: r.Y + dy, W: w, H: 1}, col)
		c.FillRect(Rect{X: r.X + ins, Y: r.Y + r.H - 1 - dy, W: w, H: 1}, col)
	}
}

// FillRoundGradient fills r with rounded corners and a vertical gradient. The caps
// take the end colors and the body the gradient, so nothing is laid twice and a
// translucent fill stays even across its width.
func FillRoundGradient(c Canvas, r Rect, radius int, top, bottom Color) {
	if r.Empty() {
		return
	}
	if radius > r.W/2 {
		radius = r.W / 2
	}
	if radius > r.H/2 {
		radius = r.H / 2
	}
	for dy := 0; dy < radius; dy++ {
		ins := int(cornerInset(radius, dy))
		if w := r.W - 2*ins; w > 0 {
			c.FillRect(Rect{X: r.X + ins, Y: r.Y + dy, W: w, H: 1}, top)
			c.FillRect(Rect{X: r.X + ins, Y: r.Y + r.H - 1 - dy, W: w, H: 1}, bottom)
		}
	}
	if mid := r.H - 2*radius; mid > 0 {
		c.FillGradient(Rect{X: r.X, Y: r.Y + radius, W: r.W, H: mid}, top, bottom)
	}
}

// StrokeRoundRect draws a width-px rounded outline of r.
func StrokeRoundRect(c Canvas, r Rect, radius, width int, col Color) {
	if r.Empty() || width <= 0 {
		return
	}
	if radius < 0 {
		radius = 0
	}
	if radius > r.W/2 {
		radius = r.W / 2
	}
	if radius > r.H/2 {
		radius = r.H / 2
	}
	// Straight edges.
	c.FillRect(Rect{X: r.X + radius, Y: r.Y, W: r.W - 2*radius, H: width}, col)               // top
	c.FillRect(Rect{X: r.X + radius, Y: r.Y + r.H - width, W: r.W - 2*radius, H: width}, col) // bottom
	c.FillRect(Rect{X: r.X, Y: r.Y + radius, W: width, H: r.H - 2*radius}, col)               // left
	c.FillRect(Rect{X: r.X + r.W - width, Y: r.Y + radius, W: width, H: r.H - 2*radius}, col) // right
	// Corner arcs.
	for dy := 0; dy < radius; dy++ {
		ins := int(cornerInset(radius, dy))
		if ins+width > radius+1 {
			continue
		}
		c.FillRect(Rect{X: r.X + ins, Y: r.Y + dy, W: width, H: 1}, col)                     // TL
		c.FillRect(Rect{X: r.X + r.W - 1 - ins, Y: r.Y + dy, W: width, H: 1}, col)           // TR
		c.FillRect(Rect{X: r.X + ins, Y: r.Y + r.H - 1 - dy, W: width, H: 1}, col)           // BL
		c.FillRect(Rect{X: r.X + r.W - 1 - ins, Y: r.Y + r.H - 1 - dy, W: width, H: 1}, col) // BR
	}
}

// cornerInset is the x inset of a rounded corner arc at row dy from the
// edge, via the circle equation (integer geometry, no allocation).
func cornerInset(radius, dy int) float64 {
	ry := float64(radius-dy) - 0.5
	if ry < 0 {
		ry = 0
	}
	if ry > float64(radius) {
		ry = float64(radius)
	}
	return float64(radius) - math.Sqrt(float64(radius*radius)-ry*ry)
}

// CornerBrackets draws L-shaped instrument ticks at the four corners of r.
func CornerBrackets(c Canvas, r Rect, length, width int, col Color) {
	if r.Empty() || length <= 0 || width <= 0 {
		return
	}
	if length > r.W/2 {
		length = r.W / 2
	}
	if length > r.H/2 {
		length = r.H / 2
	}
	w := width
	if w > length {
		w = length
	}
	// Horizontal arms.
	c.FillRect(Rect{X: r.X, Y: r.Y, W: length, H: w}, col)
	c.FillRect(Rect{X: r.X + r.W - length, Y: r.Y, W: length, H: w}, col)
	c.FillRect(Rect{X: r.X, Y: r.Y + r.H - w, W: length, H: w}, col)
	c.FillRect(Rect{X: r.X + r.W - length, Y: r.Y + r.H - w, W: length, H: w}, col)
	// Vertical arms.
	c.FillRect(Rect{X: r.X, Y: r.Y, W: w, H: length}, col)
	c.FillRect(Rect{X: r.X + r.W - w, Y: r.Y, W: w, H: length}, col)
	c.FillRect(Rect{X: r.X, Y: r.Y + r.H - length, W: w, H: length}, col)
	c.FillRect(Rect{X: r.X + r.W - w, Y: r.Y + r.H - length, W: w, H: length}, col)
}

// DashLine draws a horizontal marching-dashes line: segments advance with
// phase in px (slow-linear motion, DESIGN §0 continuous motion).
func DashLine(c Canvas, x, y, w, dashLen, gapLen int, phase float64, col Color) {
	if w <= 0 || dashLen <= 0 {
		return
	}
	if gapLen < 0 {
		gapLen = 0
	}
	cycle := dashLen + gapLen
	if cycle <= 0 {
		return
	}
	off := int(phase) % cycle
	if off < 0 {
		off += cycle
	}
	for sx := x - off; sx < x+w; sx += cycle {
		dx, seg := sx, dashLen
		if dx < x {
			seg -= x - dx
			dx = x
		}
		if dx+seg > x+w {
			seg = x + w - dx
		}
		if seg > 0 {
			c.FillRect(Rect{X: dx, Y: y, W: seg, H: 1}, col)
		}
	}
}

// BarMeter draws a rounded instrument bar: hairline track, vertical
// gradient fill up to frac, glowing tip (additive). frac clamps to [0,1].
func BarMeter(c Canvas, r Rect, frac float64, col, track Color, glow *Sprite) {
	if rb, ok := c.(interface{ RecordBar(Rect) }); ok {
		rb.RecordBar(r) // ink tracking: text over a bar is a collision
	}
	if r.Empty() {
		return
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	rad := r.H / 2
	FillRoundRect(c, r, rad, track)
	fw := int(float64(r.W) * frac)
	if fw > 0 {
		frect := Rect{X: r.X, Y: r.Y, W: fw, H: r.H}
		FillRoundRect(c, frect, rad, ScaleLum(col, 0.55))
		// The gloss on the fill's upper half is a share of the color's own
		// brightness, so a dimmed bar stays dim (DESIGN §5): a fixed lift toward
		// white would light a stale pane's bar back up.
		gloss := 0.25 * (0.2126*float64(col.R) + 0.7152*float64(col.G) + 0.0722*float64(col.B)) / 255
		c.FillGradient(Rect{X: frect.X, Y: frect.Y, W: frect.W, H: frect.H / 2},
			Lerp(col, Color{255, 255, 255, col.A}, gloss), col)
		if glow != nil {
			tip := r.H * 3
			c.BlitSpriteAdd(glow, Rect{X: r.X + fw - tip/2, Y: r.Y + r.H/2 - tip/2, W: tip, H: tip},
				0.35, col)
		}
	}
}

// Ring draws a ring gauge centred on (cx, cy): the track a baked annulus in one blit,
// and over it a continuous arc lit from 12 o'clock clockwise to frac, drawn as discs
// overlapping by half so they read as one stroke, not a row of dots. Allocation-free
// after the first ring of a size; both backends draw it identically.
func Ring(c Canvas, cx, cy, radius, thickness int, frac float64, col, track Color) {
	if radius <= thickness || thickness <= 0 {
		return
	}
	c.BlitSpriteTint(annulus(radius, thickness), Rect{X: cx - radius, Y: cy - radius, W: 2 * radius, H: 2 * radius},
		float64(track.A)/255, track)
	if frac <= 0 {
		return
	}
	if frac > 1 {
		frac = 1
	}
	mid := float64(radius) - float64(thickness)/2
	n := int(2 * math.Pi * mid / (float64(thickness) * 0.5))
	if n < 12 {
		n = 12
	}
	dot := D().Dot
	lit := int(math.Round(frac * float64(n)))
	cap := Rect{}
	for i := 0; i < lit; i++ {
		a := 2*math.Pi*float64(i)/float64(n) - math.Pi/2
		x := cx + int(math.Round(mid*math.Cos(a))) - thickness/2
		y := cy + int(math.Round(mid*math.Sin(a))) - thickness/2
		cap = Rect{X: x, Y: y, W: thickness, H: thickness}
		c.BlitSpriteTint(dot, cap, float64(col.A)/255, col)
	}
	if !cap.Empty() {
		// The arc ends in a brighter cap: the gauge's tip, where the eye reads it.
		c.BlitSpriteTint(dot, cap, float64(col.A)/255, Lerp(col, Color{255, 255, 255, col.A}, 0.45))
	}
}

// annuli are the ring tracks baked so far, by radius and thickness: a wall has a few
// ring sizes, each asked for every frame.
var annuli struct {
	sync.Mutex
	m map[[2]int]*Sprite
}

func annulus(radius, thickness int) *Sprite {
	annuli.Lock()
	defer annuli.Unlock()
	key := [2]int{radius, thickness}
	if s, ok := annuli.m[key]; ok {
		return s
	}
	if annuli.m == nil {
		annuli.m = map[[2]int]*Sprite{}
	}
	s := NewAnnulus(radius, thickness)
	annuli.m[key] = s
	return s
}

// NewAnnulus bakes a white anti-aliased ring of the outer radius and stroke
// thickness, 2·radius square.
func NewAnnulus(radius, thickness int) *Sprite {
	n := 2 * radius
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	outer, inner := float64(radius), float64(radius-thickness)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			d := math.Hypot(float64(x)+0.5-outer, float64(y)+0.5-outer)
			cov := math.Min(d-inner+0.5, outer-d+0.5)
			if cov < 0 {
				cov = 0
			}
			if cov > 1 {
				cov = 1
			}
			i := (y*n + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(cov*255)
		}
	}
	return s
}

// Ripple draws a ring expanding from radius outward as p runs from 0 to 1, fading as
// it goes: a gauge's beat while it runs near full. One additive blit of the baked ring.
func Ripple(c Canvas, cx, cy, radius int, p float64, col Color) {
	if p < 0 || p >= 1 || radius <= 0 {
		return
	}
	size := int(float64(2*radius) * (1 + 0.9*p))
	c.BlitSpriteAdd(D().Ripple, Rect{X: cx - size/2, Y: cy - size/2, W: size, H: size}, 0.35*(1-p), col)
}

// LED draws a status dot with a soft pulsing aura (pulse in [0,1] scales
// the halo — the body stays steady so the state never flickers).
func LED(c Canvas, x, y, size int, col Color, pulse float64, glow *Sprite) {
	if size < 2 {
		size = 2
	}
	if glow != nil {
		aura := size*2 + int(float64(size)*pulse)
		c.BlitSpriteAdd(glow, Rect{X: x + size/2 - aura/2, Y: y + size/2 - aura/2, W: aura, H: aura},
			0.18+0.32*pulse, col)
	}
	FillRoundRect(c, Rect{X: x, Y: y, W: size, H: size}, size/2, col)
}

// SheenSweep draws a moving soft highlight band across r at position t in
// [0,1] (fraction of the sweep travel). Slow sweeps make glass feel alive.
func SheenSweep(c Canvas, r Rect, t float64, band *Sprite, alpha float64) {
	if r.Empty() || band == nil {
		return
	}
	bw := r.W / 2
	if bw < 8 {
		bw = r.W
	}
	x := r.X - bw + int(t*float64(r.W+bw))
	c.BlitSpriteTint(band, Rect{X: x, Y: r.Y, W: bw, H: r.H}, alpha, Color{255, 255, 255, 255})
}

// ScanSweep draws the event scan band (alert/incident arrival) moving
// left→right across r at eased position t in [0,1], tinted by col.
func ScanSweep(c Canvas, r Rect, t float64, col Color, band *Sprite) {
	if r.Empty() || band == nil {
		return
	}
	bw := r.W / 4
	if bw < 8 {
		bw = r.W / 2
	}
	if bw < 4 {
		bw = 4
	}
	x := r.X - bw/2 + int(t*float64(r.W))
	// Event envelope: brighter mid-sweep, gone at both ends.
	env := math.Sin(math.Pi * clamp01(t))
	c.BlitSpriteAdd(band, Rect{X: x, Y: r.Y, W: bw, H: r.H}, 0.28*env, col)
}

// GlowText draws text with an additive halo behind it (hero numerals,
// live values — DESIGN §0 glow discipline) and returns the pen advance.
func GlowText(c Canvas, atlas *Atlas, s string, x, y int, col Color, glow *Sprite, strength float64) int {
	if glow != nil && strength > 0 && atlas != nil {
		w := atlas.MeasureString(s)
		h := atlas.LineHeight
		pad := h / 3
		c.BlitSpriteAdd(glow, Rect{X: x - pad, Y: y - pad/2, W: w + 2*pad, H: h + pad},
			0.30*strength, col)
	}
	return c.DrawText(atlas, s, x, y, col)
}

// GlowTextBytes is GlowText for scratch-formatted strings.
func GlowTextBytes(c Canvas, atlas *Atlas, s []byte, x, y int, col Color, glow *Sprite, strength float64) int {
	if glow != nil && strength > 0 && atlas != nil {
		w := atlas.MeasureBytes(s)
		h := atlas.LineHeight
		pad := h / 3
		c.BlitSpriteAdd(glow, Rect{X: x - pad, Y: y - pad/2, W: w + 2*pad, H: h + pad},
			0.30*strength, col)
	}
	return c.DrawTextBytes(atlas, s, x, y, col)
}

// DrawSpaced draws text with extra letter-spacing (uppercase labels,
// DESIGN §0 typography) and returns the pen advance. Allocation-free.
// Spacing sits between glyphs, not after the last one.
func DrawSpaced(c Canvas, atlas *Atlas, s string, x, y, spacing int, col Color) int {
	pen := x
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		s = s[n:]
		if r == utf8.RuneError && n <= 1 {
			continue
		}
		pen += c.DrawGlyph(atlas, r, pen, y, col)
		if len(s) > 0 {
			pen += spacing
		}
	}
	return pen - x
}

// DrawSpacedFit is DrawSpaced with the line fitted to maxW: when the
// letterspaced label overflows, it is truncated before ink placement
// and finished with "…" (DESIGN fitment discipline: no clipped glyphs).
func DrawSpacedFit(c Canvas, atlas *Atlas, s string, x, y, spacing, maxW int, col Color) int {
	if atlas == nil {
		return 0
	}
	ell := atlas.MeasureString("…")
	full := 0
	for _, r := range s {
		g, ok := atlas.Glyphs[r]
		if !ok {
			g = atlas.Glyphs['?']
		}
		full += g.Advance + spacing
	}
	full -= spacing
	if full <= maxW {
		return DrawSpaced(c, atlas, s, x, y, spacing, col)
	}
	pen := x
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		s = s[n:]
		if r == utf8.RuneError && n <= 1 {
			continue
		}
		g, ok := atlas.Glyphs[r]
		if !ok {
			g = atlas.Glyphs['?']
		}
		adv := g.Advance
		if pen-x+adv+spacing+ell > maxW {
			pen += c.DrawGlyph(atlas, '…', pen, y, col)
			return pen - x
		}
		pen += c.DrawGlyph(atlas, r, pen, y, col)
		if len(s) > 0 {
			pen += spacing
		}
	}
	return pen - x
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// DrawFit draws s on one line inside maxW pixels, ellipsizing with "…"
// when it overflows (DESIGN fitment discipline: nothing ever crosses its
// rect). Allocation-free — substring views and the DrawGlyph path.
func DrawFit(c Canvas, atlas *Atlas, s string, x, y, maxW int, col Color) int {
	if atlas == nil {
		return 0
	}
	ell := atlas.MeasureString("…")
	if atlas.MeasureString(s) <= maxW {
		return c.DrawText(atlas, s, x, y, col)
	}
	w, cut := 0, 0
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 {
			i++
			continue
		}
		g, ok := atlas.Glyphs[r]
		if !ok {
			g = atlas.Glyphs['?']
		}
		if w+g.Advance+ell > maxW {
			break
		}
		w += g.Advance
		cut = i + n
		i += n
	}
	pen := c.DrawText(atlas, s[:cut], x, y, col)
	return c.DrawText(atlas, "…", x+pen, y, col) + pen
}

// DrawFitBytes is DrawFit for scratch-formatted values.
func DrawFitBytes(c Canvas, atlas *Atlas, s []byte, x, y, maxW int, col Color) int {
	if atlas == nil {
		return 0
	}
	ell := atlas.MeasureString("…")
	if atlas.MeasureBytes(s) <= maxW {
		return c.DrawTextBytes(atlas, s, x, y, col)
	}
	w, cut := 0, 0
	for i := 0; i < len(s); {
		r, n := decodeRune(s[i:])
		g, ok := atlas.Glyphs[r]
		if !ok {
			g = atlas.Glyphs['?']
		}
		if w+g.Advance+ell > maxW {
			break
		}
		w += g.Advance
		cut = i + n
		i += n
	}
	pen := c.DrawTextBytes(atlas, s[:cut], x, y, col)
	return c.DrawText(atlas, "…", x+pen, y, col) + pen
}
