package render

import (
	"math"
	"sync"
)

// Decor is the precomputed decoration kit for the DESIGN §0 visual
// language: radial glow sprites (halos, tips, LEDs) and the soft band
// (sheen/scan sweeps). Everything is built ONCE at init — the draw path
// only ever blits, never generates (PLAN.md zero-alloc budget).
type Decor struct {
	Glow   *Sprite // 256x256 radial falloff, white (hero halos, bloom)
	Core   *Sprite // 96x96 tighter radial, white (LEDs, sparkline tips)
	Band   *Sprite // 384x64 soft band (sheen sweep strips)
	Shadow *Sprite // 128x128 soft drop-shadow blob (glass depth, §0)
	Dot    *Sprite // 32x32 anti-aliased disc (ring gauge segments)
	ShadeL *Sprite // 64x1 shadow ramp, dark at its right edge: a pane's left side
	ShadeR *Sprite // 64x1 shadow ramp, dark at its left edge: a pane's right side
	Shaft  *Sprite // 512x512 soft diagonal band, white: a shaft of light in the room
	Ripple *Sprite // 96x96 thin ring, white: a gauge's pulse
	Star5  *Sprite // 64x64 five-point star, white: an ornament kind
	Star6  *Sprite // 64x64 six-point crystal star, white: an ornament kind
	Flake  *Sprite // 64x64 six-armed snowflake crystal, white: the season's near snow + an ornament kind
	Ball   *Sprite // 64x64 bauble: a shaded disc with a bright highlight and a cap: an ornament kind
	Tree   *Sprite // 64x64 solid little fir tree: three tiers and a trunk: an ornament kind

	// The garland's bulb shapes (operator 2026-12-15: "the gerland still look
	// like shit bre / its just a line with dots"). A real string of lights is not
	// a row of identical dots: the bulbs vary in shape (a round globe, a long
	// C7/C9 teardrop, a candle) and every bulb sits in a small socket on the
	// wire. These are the shapes the garland strings; alpha only, the bulb's
	// color is the tint. Built once at init; the draw path only blits them.
	BulbRound *Sprite // 32x32 round globe bulb with a socket collar at the top
	BulbDrop  *Sprite // 32x40 teardrop bulb (C7/C9): a long oval hanging from a socket
	BulbCone  *Sprite // 32x40 candle/cone bulb: a tapered flame shape in a socket
}

var (
	decorOnce sync.Once
	decorKit  *Decor
)

// D returns the shared decoration kit, built on first use.
func D() *Decor {
	decorOnce.Do(func() {
		decorKit = &Decor{
			Glow:   NewRadial(256, 2.2),
			Core:   NewRadial(96, 1.6),
			Band:   NewBand(384, 64),
			Shadow: NewShadowSprite(128),
			Dot:    NewDisc(32),
			ShadeL: NewRamp(64, true),
			ShadeR: NewRamp(64, false),
			Shaft:  NewShaft(512),
			Ripple: NewAnnulus(48, 3),
			Star5:  NewStar5(64),
			Star6:  NewStar6(64),
			Flake:  NewFlake(64),
			Ball:   NewBall(64),
			Tree:   NewTree(64),

			BulbRound: NewBulbRound(32, 32),
			BulbDrop:  NewBulbDrop(32, 40),
			BulbCone:  NewBulbCone(32, 40),
		}
	})
	return decorKit
}

// NewRadial builds an NxN white sprite whose alpha falls off radially as
// (1-d)^falloff (d = distance from center in unit radius). Used for glow
// halos (additive) and soft masks.
func NewRadial(size int, falloff float64) *Sprite {
	s := &Sprite{W: size, H: size, Pix: make([]byte, size*size*4), Opaque: false}
	c := float64(size-1) / 2
	for y := 0; y < size; y++ {
		dy := (float64(y) - c) / (c + 0.5)
		for x := 0; x < size; x++ {
			dx := (float64(x) - c) / (c + 0.5)
			d := math.Sqrt(dx*dx + dy*dy)
			a := 0.0
			if d < 1 {
				a = math.Pow(1-d, falloff)
			}
			i := (y*size + x) * 4
			v := uint8(a * 255)
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, v
		}
	}
	return s
}

// NewRamp builds a w×1 black sprite whose alpha runs from nothing to full along x
// (darkAtRight) or from full to nothing. Stretched down a pane's side it is the shadow
// the pane casts there in one blit, where a column of fills would cost a draw call per
// pixel of spread.
func NewRamp(w int, darkAtRight bool) *Sprite {
	s := &Sprite{W: w, H: 1, Pix: make([]byte, w*4)}
	for x := 0; x < w; x++ {
		t := float64(x) / float64(w-1)
		if !darkAtRight {
			t = 1 - t
		}
		s.Pix[x*4+3] = uint8(t * 255)
	}
	return s
}

// NewShaft builds an n×n white sprite with a soft band along its anti-diagonal, from
// the top right to the bottom left, fading toward the sprite's edge so no border shows
// when it drifts over the room: a shaft of light from above, caught by the air.
func NewShaft(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			d := math.Abs(float64(x+y)-float64(n-1)) / float64(n) // 0 on the diagonal
			band := 1 - d/0.32
			if band < 0 {
				band = 0
			}
			dx := (float64(x)/float64(n-1) - 0.5) * 2
			dy := (float64(y)/float64(n-1) - 0.5) * 2
			edge := 1 - (dx*dx+dy*dy)/2
			if edge < 0 {
				edge = 0
			}
			i := (y*n + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(band*band*edge*255)
		}
	}
	return s
}

// NewDisc builds an NxN white anti-aliased disc: full alpha inside, one pixel of
// falloff at the edge.
func NewDisc(size int) *Sprite {
	s := &Sprite{W: size, H: size, Pix: make([]byte, size*size*4)}
	c := float64(size-1) / 2
	radius := float64(size) / 2
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			d := math.Hypot(float64(x)-c, float64(y)-c)
			a := radius - d
			if a < 0 {
				a = 0
			}
			if a > 1 {
				a = 1
			}
			i := (y*size + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a*255)
		}
	}
	return s
}

// NewBand builds a w×h white sprite with a soft 2-D profile: sin² along x
// (band direction) × sin along y (soft top/bottom). Sheen sweeps stretch
// it across a panel.
func NewBand(w, h int) *Sprite {
	s := &Sprite{W: w, H: h, Pix: make([]byte, w*h*4)}
	for y := 0; y < h; y++ {
		ay := math.Sin(math.Pi * (float64(y) + 0.5) / float64(h))
		for x := 0; x < w; x++ {
			ax := math.Sin(math.Pi * (float64(x) + 0.5) / float64(w))
			a := ax * ax * ay
			i := (y*w + x) * 4
			v := uint8(a * 255)
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, v
		}
	}
	return s
}

// NewStar5 builds an NxN white five-point star sprite: the topper that a
// card wears on the season (the operator: "think stickers"). Built once at
// init; the draw path only ever blits it. The inner radius is the pentagon's
// (golden ratio), so the star reads as a star, not a burst.
func NewStar5(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	c := float64(n-1) / 2
	rO := float64(n) / 2 * 0.98
	rI := rO * math.Cos(4*math.Pi/10) / math.Cos(math.Pi/10) // pentagon ratio
	var ax, ay [10]float64
	for k := 0; k < 10; k++ {
		r := rO
		if k%2 == 1 {
			r = rI
		}
		a := math.Pi/2 + float64(k)*math.Pi/5
		ax[k], ay[k] = c+math.Cos(a)*r, c-math.Sin(a)*r
	}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			in := 0
			for i := 0; i < 10; i++ {
				j := (i + 9) % 10
				d := (ax[j]-ax[i])*(py-ay[i]) - (ay[j]-ay[i])*(px-ax[i])
				if d > 0 {
					in++
				}
			}
			if in%2 == 0 {
				continue
			}
			i := (y*n + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, 255
		}
	}
	return s
}

// NewStar6 builds an NxN white six-point crystal star: a thin six-pointed
// star (the snowflake's cousin) — one of the ornament kinds a card may wear.
// Built once at init; the draw path only ever blits it.
func NewStar6(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	c := float64(n-1) / 2
	rO := float64(n) / 2 * 0.98
	rI := rO * 0.42
	var ax, ay [12]float64
	for k := 0; k < 12; k++ {
		r := rO
		if k%2 == 1 {
			r = rI
		}
		a := math.Pi/2 + float64(k)*math.Pi/6
		ax[k], ay[k] = c+math.Cos(a)*r, c-math.Sin(a)*r
	}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			in := 0
			for i := 0; i < 12; i++ {
				j := (i + 11) % 12
				d := (ax[j]-ax[i])*(py-ay[i]) - (ay[j]-ay[i])*(px-ax[i])
				if d > 0 {
					in++
				}
			}
			if in%2 == 0 {
				continue
			}
			i := (y*n + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, 255
		}
	}
	return s
}

// NewBall builds an NxN white bauble sprite: a shaded disc (a soft radial
// highlight in the upper left, a darker lower right) under a small cap with a
// ring — a Christmas ball. Alpha only: the ornament's color is the tint.
func NewBall(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	c := float64(n-1) / 2
	bodyR := float64(n) * 0.34 // the ball's body (leaves room for the cap)
	cy := c + float64(n)*0.06  // the body sits below the cap
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			d := math.Hypot(px-c, py-cy)
			a := 0.0
			if d < bodyR {
				// Shaded sphere: bright toward the upper left, dark toward the lower right.
				hx, hy := px-c+bodyR*0.35, py-cy+bodyR*0.35
				hd := math.Hypot(hx, hy) / (bodyR * 1.15)
				a = math.Max(0, 1-hd) * 255
				if d > bodyR-1.5 { // one px of edge falloff
					a *= (bodyR - d) / 1.5
				}
				if a > 255 {
					a = 255
				}
			}
			// The cap: a small rectangle with a ring on top.
			capX := math.Abs(px - c)
			if capX < float64(n)*0.09 && py > cy-bodyR-float64(n)*0.10 && py < cy-bodyR {
				a = 255
			}
			if capX < float64(n)*0.05 && py > cy-bodyR-float64(n)*0.16 && py <= cy-bodyR-float64(n)*0.10 {
				a = 255
			}
			if a > 0 {
				i := (y*n + x) * 4
				s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a)
			}
		}
	}
	return s
}

// NewTree builds an NxN white fir-tree sprite: three tiers, widest at the
// bottom, on a small trunk — the season's most literal shape. Alpha only:
// the ornament's color is the tint.
func NewTree(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	c := float64(n-1) / 2
	topY := float64(n) * 0.06
	botY := float64(n) * 0.80
	trunkTop := botY
	trunkBot := float64(n) * 0.94
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			a := 0.0
			if py >= topY && py < trunkTop {
				f := (py - topY) / (trunkTop - topY)
				halfW := float64(n) * (0.08 + 0.40*f)
				if math.Abs(px-c) < halfW {
					a = 255
					if py > topY && math.Abs(px-c) < halfW*(1-f*0.55) {
						a = 255
					}
				}
			} else if py >= trunkTop && py < trunkBot && math.Abs(px-c) < float64(n)*0.07 {
				a = 255
			}
			if a > 0 {
				i := (y*n + x) * 4
				s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a)
			}
		}
	}
	return s
}

// NewFlake builds an NxN white six-armed snowflake crystal: the season's near
// snow (operator 2026-12-11: "not like flakes tho" — the near layer must read
// as a FLAKE, not a soft disc of light). Six arms at 60° with tapered length,
// a small central body, and one branch pair per arm — thin enough to read as
// a crystal at distance, bright enough to stand over the glass. Built once at
// init; the draw path only ever blits it.
func NewFlake(n int) *Sprite {
	s := &Sprite{W: n, H: n, Pix: make([]byte, n*n*4)}
	c := float64(n-1) / 2
	R := float64(n) / 2
	arm := func(theta float64) float64 {
		// 1 on the arm's centerline, fading over a ~16° half-width toward
		// the neighbor's direction.
		half := 0.28
		return math.Max(0, 1-math.Abs(theta)/half)
	}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			dx, dy := float64(x)+0.5-c, float64(y)+0.5-c
			d := math.Hypot(dx, dy)
			if d >= R {
				continue
			}
			a := math.Atan2(dy, dx)
			alpha := 0.0
			for k := 0; k < 6; k++ {
				tk := a - float64(k)*math.Pi/3
				for tk > math.Pi {
					tk -= 2 * math.Pi
				}
				for tk < -math.Pi {
					tk += 2 * math.Pi
				}
				p := arm(tk)
				if p <= 0 {
					continue
				}
				// The arm tapers: full to 65% of the radius, then thinning.
				fall := math.Max(0, 1-d/(R*0.96))
				var taper float64 = 1
				if d > R*0.62 {
					taper = math.Max(0, 1-(d-R*0.62)/(R*0.34))
				}
				b := p * fall * (0.45 + 0.55*taper)
				if b > alpha {
					alpha = b
				}
				// One branch pair out each arm at 55%: the flake's signature.
				if d > R*0.30 && d < R*0.55 {
					bp := math.Max(0, 1-math.Abs(tk+0.5)/0.17) + math.Max(0, 1-math.Abs(tk-0.5)/0.17)
					if bp > 0 && d > R*0.38 {
						if bb := 0.8 * bp * math.Max(0, 1-math.Abs(d-R*0.47)/(R*0.16)); bb > alpha {
							alpha = bb
						}
					}
				}
			}
			// The central body: a small solid hexagon so the arms have a heart.
			hex := 1 - d/(R*0.13)
			if hex > 0 && hex > alpha {
				alpha = hex
			}
			if alpha <= 0.02 {
				continue
			}
			i := (y*n + x) * 4
			s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(alpha*255)
		}
	}
	return s
}

// NewBulbRound builds an nw×nh white round globe bulb: a sphere with a small
// socket collar at the top where it meets the wire. The collar is a short
// tapered neck; the globe hangs below it. Alpha only: the bulb's color is the
// tint. Built once at init; the draw path only blits it.
func NewBulbRound(nw, nh int) *Sprite {
	s := &Sprite{W: nw, H: nh, Pix: make([]byte, nw*nh*4)}
	cx := float64(nw) / 2
	// The socket collar: a short neck at the top, ~18% of the height.
	neckTop := float64(nh) * 0.06
	neckBot := float64(nh) * 0.24
	neckHW := float64(nw) * 0.14 // half-width of the neck
	// The globe: a sphere below the neck, ~62% of the height.
	globeTop := neckBot
	globeBot := float64(nh) * 0.94
	globeR := (globeBot - globeTop) / 2
	globeCY := (globeTop + globeBot) / 2
	for y := 0; y < nh; y++ {
		for x := 0; x < nw; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			a := 0.0
			// The neck: a tapered rectangle from neckTop to globeTop.
			if py >= neckTop && py < neckBot {
				f := (py - neckTop) / (neckBot - neckTop)
				hw := neckHW * (1 - 0.3*f) // tapers slightly inward
				if math.Abs(px-cx) < hw {
					a = 1
				}
			}
			// The globe: a sphere with a soft edge and a bright highlight.
			if py >= globeTop && py <= globeBot {
				d := math.Hypot(px-cx, py-globeCY)
				if d < globeR {
					// Shaded sphere: bright toward the upper left.
					hx, hy := px-cx+globeR*0.3, py-globeCY+globeR*0.3
					hd := math.Hypot(hx, hy) / (globeR * 1.2)
					a = math.Max(0, 1-hd*0.7)
					if d > globeR-1.5 {
						a *= (globeR - d) / 1.5
					}
				}
			}
			if a > 0.02 {
				i := (y*nw + x) * 4
				s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a*255)
			}
		}
	}
	return s
}

// NewBulbDrop builds an nw×nh white teardrop bulb (C7/C9 style): a long oval
// hanging from a socket at the top. The classic Christmas-light shape. Alpha
// only: the bulb's color is the tint. Built once at init; the draw path only
// blits it.
func NewBulbDrop(nw, nh int) *Sprite {
	s := &Sprite{W: nw, H: nh, Pix: make([]byte, nw*nh*4)}
	cx := float64(nw) / 2
	// The socket: a short collar at the top, ~16% of the height.
	neckTop := float64(nh) * 0.04
	neckBot := float64(nh) * 0.20
	neckHW := float64(nw) * 0.16
	// The teardrop: a long oval from neckBot to the bottom, widest at ~40% down.
	dropTop := neckBot
	dropBot := float64(nh) * 0.96
	dropH := dropBot - dropTop
	dropCY := dropTop + dropH*0.45 // the widest point sits above center
	dropRX := float64(nw) * 0.38   // horizontal radius
	dropRY := dropH * 0.52         // vertical radius
	for y := 0; y < nh; y++ {
		for x := 0; x < nw; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			a := 0.0
			// The socket neck.
			if py >= neckTop && py < neckBot {
				if math.Abs(px-cx) < neckHW {
					a = 1
				}
			}
			// The teardrop: an ellipse with a pointed top (the drop tapering
			// into the socket) and a rounded bottom.
			if py >= dropTop && py <= dropBot {
				// Horizontal radius varies with height: narrow at the top
				// (tapering into the socket), widest at dropCY, rounded at
				// the bottom.
				f := (py - dropTop) / dropH // 0 at top, 1 at bottom
				rx := dropRX * math.Sin(math.Pi*f*0.85+0.15*math.Pi)
				if rx < 0 {
					rx = 0
				}
				dy := (py - dropCY) / dropRY
				dx := (px - cx) / rx
				d := math.Sqrt(dx*dx + dy*dy)
				if d < 1 {
					// Shaded: bright toward the upper left.
					hx, hy := px-cx+rx*0.25, py-dropCY+dropRY*0.25
					hd := math.Hypot(hx/rx, hy/dropRY) / 1.3
					a = math.Max(0, 1-hd*0.6)
					if d > 0.92 {
						a *= (1 - d) / 0.08
					}
				}
			}
			if a > 0.02 {
				i := (y*nw + x) * 4
				s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a*255)
			}
		}
	}
	return s
}

// NewBulbCone builds an nw×nh white candle/cone bulb: a tapered flame shape
// hanging from a socket. The classic C9 candle style. Alpha only: the bulb's
// color is the tint. Built once at init; the draw path only blits it.
func NewBulbCone(nw, nh int) *Sprite {
	s := &Sprite{W: nw, H: nh, Pix: make([]byte, nw*nh*4)}
	cx := float64(nw) / 2
	// The socket: a short collar at the top, ~14% of the height.
	neckTop := float64(nh) * 0.04
	neckBot := float64(nh) * 0.18
	neckHW := float64(nw) * 0.18
	// The cone: tapers from a wide base at the bottom to a point at the top,
	// hanging from the socket. The classic candle-flame silhouette.
	coneTop := neckBot
	coneBot := float64(nh) * 0.96
	coneH := coneBot - coneTop
	baseHW := float64(nw) * 0.36 // half-width at the base
	for y := 0; y < nh; y++ {
		for x := 0; x < nw; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			a := 0.0
			// The socket neck.
			if py >= neckTop && py < neckBot {
				if math.Abs(px-cx) < neckHW {
					a = 1
				}
			}
			// The cone: a triangle with a rounded base, point up.
			if py >= coneTop && py <= coneBot {
				f := (py - coneTop) / coneH // 0 at top (point), 1 at base
				hw := baseHW * f            // widens toward the base
				if math.Abs(px-cx) < hw {
					// Shaded: bright toward the center, dimmer at the edges.
					edge := math.Abs(px-cx) / hw
					a = 1 - edge*0.4
					// Rounded base: the bottom edge curves.
					if f > 0.88 {
						bf := (f - 0.88) / 0.12
						a *= 1 - bf*0.3
					}
				}
			}
			if a > 0.02 {
				i := (y*nw + x) * 4
				s.Pix[i], s.Pix[i+1], s.Pix[i+2], s.Pix[i+3] = 255, 255, 255, uint8(a*255)
			}
		}
	}
	return s
}

// NewGround bakes the room: a deep vertical gradient times a soft vignette. Opaque, so
// the per-frame blit is a row-copy fast path. The grid is the atmosphere's, drawn live
// so it can move. The gradient runs through a richer indigo midtone (the room's depth:
// a lit top, a deep indigo belly, a near-black floor) so the room reads as a space with
// atmosphere, not a flat black field (operator 2026-12-15: "it still looks like a
// shit"). The vignette keeps the corners dark so the panes stay the lighter plane, and
// the center always reads brightest (the vignette's contract).
func NewGround(w, h int, top, bottom Color) *Sprite {
	// The belly: the room's own indigo at its deepest — the cool light deepened. It is
	// a TINT toward the cool family, never darker than the darker of the two ends, so
	// the vertical gradient never inverts and the vignette's center-brightest contract
	// holds (TestGroundVignetteDarkensEdges). A hue the palette holds.
	belly := Color{R: top.R/3 + bottom.R/6, G: top.G/4 + bottom.G/6, B: top.B/2 + bottom.B/3, A: 255}
	// Keep the belly no darker than either end on any channel (a tint, not a hole).
	if belly.R < minU8(top.R, bottom.R) {
		belly.R = minU8(top.R, bottom.R)
	}
	if belly.G < minU8(top.G, bottom.G) {
		belly.G = minU8(top.G, bottom.G)
	}
	if belly.B < minU8(top.B, bottom.B) {
		belly.B = minU8(top.B, bottom.B)
	}
	s := &Sprite{W: w, H: h, Pix: make([]byte, w*h*4), Opaque: true}
	for y := 0; y < h; y++ {
		f := float64(y) / float64(h-1)
		// Two-stage vertical gradient: top -> belly (the upper 60%), belly -> bottom
		// (the lower 40%). The belly sits at 0.6 so the room's depth reads in the
		// middle of the wall, behind the panes.
		var base Color
		if f < 0.6 {
			base = Lerp(top, belly, f/0.6)
		} else {
			base = Lerp(belly, bottom, (f-0.6)/0.4)
		}
		for x := 0; x < w; x++ {
			dx := (float64(x)/float64(w-1) - 0.5) * 2
			dy := (float64(y)/float64(h-1) - 0.5) * 2
			d := math.Sqrt(dx*dx+dy*dy) / math.Sqrt2 // 0 center, 1 corner
			v := 1 - 0.45*math.Pow(d, 2.2)
			i := (y*w + x) * 4
			s.Pix[i] = clampByte(float64(base.R) * v)
			s.Pix[i+1] = clampByte(float64(base.G) * v)
			s.Pix[i+2] = clampByte(float64(base.B) * v)
			s.Pix[i+3] = 255
		}
	}
	return s
}

func minU8(a, b uint8) uint8 {
	if a < b {
		return a
	}
	return b
}
