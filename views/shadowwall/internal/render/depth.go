package render

import (
	"math"
	"sync"
)

// NewShadowSprite bakes a soft drop-shadow blob (dark, radial falloff): the shadow
// under an opaque plane (precomputed once).
func NewShadowSprite(size int) *Sprite {
	s := &Sprite{W: size, H: size, Pix: make([]byte, size*size*4)}
	c := float64(size-1) / 2
	for y := 0; y < size; y++ {
		dy := (float64(y) - c) / (c + 0.5)
		for x := 0; x < size; x++ {
			dx := (float64(x) - c) / (c + 0.5)
			d := math.Sqrt(dx*dx + dy*dy)
			a := 0.0
			if d < 1 {
				a = math.Pow(1-d, 0.7) * 0.6
			}
			i := (y*size + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2] = 0, 0, 0
			s.Pix[i+3] = uint8(a * 255)
		}
	}
	return s
}

// ShadowUnder draws the soft drop shadow under an opaque panel rect at a depth
// offset.
func ShadowUnder(c Canvas, r Rect, shadow *Sprite, depth int) {
	if shadow == nil || r.Empty() {
		return
	}
	m := r.H / 12
	if m < 8 {
		m = 8
	}
	c.BlitSpriteTint(shadow, Rect{X: r.X - m, Y: r.Y - m + depth, W: r.W + 2*m, H: r.H + 2*m},
		0.75, Color{0, 0, 0, 255})
}

// NewCornerShade bakes one corner of a pane's shadow: an n×n black sprite whose alpha
// is nothing inside the pane's arc (radius around (cx, cy), in sprite pixels) and falls
// from full at the arc to nothing spread px further out, so the corner continues the
// straight edges' falloff around the curve.
func NewCornerShade(n, radius, spread, cx, cy int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			d := math.Hypot(float64(cx)-(float64(x)+0.5), float64(cy)-(float64(y)+0.5))
			if d < float64(radius) {
				continue // under the glass: nothing
			}
			t := (d - float64(radius)) / float64(spread)
			if t > 1 {
				t = 1
			}
			s.Pix[(y*n+x)*4+3] = uint8((1 - t) * 255)
		}
	}
	return s
}

// cornerShades are the four corner sprites of the last (radius, spread) pair asked
// for, baked once and blitted since: top-left, top-right, bottom-left, bottom-right.
var cornerShades struct {
	sync.Mutex
	radius, spread int
	q              [4]*Sprite
}

func cornerSprites(radius, spread int) *[4]*Sprite {
	cs := &cornerShades
	cs.Lock()
	defer cs.Unlock()
	if cs.q[0] == nil || cs.radius != radius || cs.spread != spread {
		n := radius + spread
		// The arc's center, per corner, in the sprite's own pixels.
		for i, at := range [4][2]int{{n, n}, {0, n}, {n, 0}, {0, 0}} {
			cs.q[i] = NewCornerShade(n, radius, spread, at[0], at[1])
		}
		cs.radius, cs.spread = radius, spread
	}
	return &cs.q
}

// ShadowAround casts a translucent pane's shadow onto the room around it, never under
// it (a shadow under the glass would show through and darken what the glass is there
// to show): spread px out on every side, falling from alpha at the rim to nothing,
// the corners continuing the falloff around the pane's arc. light is where the room's
// light stands, -1 left of the pane to 1 right of it: the side facing it is lit and
// carries less shadow, the far side more, so a pane leans away from a light that
// moves. Eight draws, since every primitive is a draw call on the GPU backend: two
// gradients, two ramp blits for the sides, four corner blits. Allocation-free after
// the first call for a radius.
func ShadowAround(c Canvas, r Rect, radius, spread int, alpha, light float64) {
	if r.Empty() || spread <= 0 || alpha <= 0 {
		return
	}
	if light < -1 {
		light = -1
	}
	if light > 1 {
		light = 1
	}
	left, right := min(1, alpha*(1+0.5*light)), min(1, alpha*(1-0.5*light))
	if radius > r.W/2 {
		radius = r.W / 2
	}
	if radius > r.H/2 {
		radius = r.H / 2
	}
	ink := Color{0, 0, 0, 255}
	rim := Color{0, 0, 0, uint8(255 * alpha)}
	none := Color{0, 0, 0, 0}
	c.FillGradient(Rect{X: r.X + radius, Y: r.Y - spread, W: r.W - 2*radius, H: spread}, none, rim)
	c.FillGradient(Rect{X: r.X + radius, Y: r.Y + r.H, W: r.W - 2*radius, H: spread}, rim, none)
	d := D()
	c.BlitSpriteTint(d.ShadeL, Rect{X: r.X - spread, Y: r.Y + radius, W: spread, H: r.H - 2*radius}, left, ink)
	c.BlitSpriteTint(d.ShadeR, Rect{X: r.X + r.W, Y: r.Y + radius, W: spread, H: r.H - 2*radius}, right, ink)
	q := cornerSprites(radius, spread)
	n := radius + spread
	c.BlitSpriteTint(q[0], Rect{X: r.X - spread, Y: r.Y - spread, W: n, H: n}, left, ink)
	c.BlitSpriteTint(q[1], Rect{X: r.X + r.W - radius, Y: r.Y - spread, W: n, H: n}, right, ink)
	c.BlitSpriteTint(q[2], Rect{X: r.X - spread, Y: r.Y + r.H - radius, W: n, H: n}, left, ink)
	c.BlitSpriteTint(q[3], Rect{X: r.X + r.W - radius, Y: r.Y + r.H - radius, W: n, H: n}, right, ink)
}
