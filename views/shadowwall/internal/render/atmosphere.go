package render

import "math"

// Lights are the room's colors: the cool light that drifts behind the glass and the
// flame's bright light (its body is the cool light deepened). The theme supplies them
// (Atmosphere.Light). The room is cold through and through: no warm light in it (the
// operator, M18: the orange looked off).
type Lights struct {
	Cool, Flame Color
}

// Atmosphere is the room behind the glass: a near-black ground (baked once), two grid
// planes that drift at different speeds, the living flame rising from the foot of the
// wall, a few very large soft lights drifting slowly enough never to be seen moving,
// and once a minute a soft shaft of light passing across the room. The panes are
// translucent and hold still over all of it: the depth is the parallax between what
// moves behind the glass and the glass.
type Atmosphere struct {
	ground *Sprite
	w, h   int
	t      float64
	lights Lights
	sweep  Sweep
	Ember  Embers // dust drifting up in the room's light
	Snow   Snow   // the season's breath: flakes settling down through the light
	// Flame is the living flame's strength at rest in [0,1] (flameBase; 0 is none). It
	// breathes on a slow swell and flares with the shared flame clock's episodes.
	Flame float64
	// Dark drops the lights, the grids, the flame and the sweep: full-canvas additive
	// blits are nothing to a GPU and half the frame rate to the software fallback.
	Dark bool
}

// The flame's life: its strength at rest, the period of its breath and how far it
// swells, and how much an episode of the shared flame clock flares it. The strength is
// sized so the flame's mean never lifts the room above the glass (DESIGN §2, the
// ground sits below the glass; tested in flamefield_test.go and hierarchy_test.go).
const (
	flameBase   = 0.5
	flameBreath = 7.3
	flameSwell  = 0.18
	flameFlare  = 0.3
)

// grids are the room's two planes, far and near: the far one wide, slow and a touch
// brighter; the near one fine, faster and fainter. Drifting at different speeds under
// panes that hold still, they read as depth.
var grids = [...]struct {
	pitch  int
	dx, dy float64 // px/s
	alpha  uint8
}{
	{256, 0.45, 0.28, 18},
	{64, 1.3, 0.8, 9},
}

// sweepPeriod is how often the shaft of light crosses the room, in seconds; sweepAlpha
// its brightness and sweepWidth its width as a share of the canvas. It is the room's
// one moving light: the glass catches it, the rims brighten and the shadows lean away
// as it passes (LightX).
const (
	sweepPeriod = 53.0
	sweepAlpha  = 0.16
	sweepWidth  = 0.22
)

// shafts are two diagonal shafts of light drifting across the room behind the panes,
// a far one (large, slow, faint) and a nearer one: dust in a light from above. Size as
// a share of the canvas width, speed in px/s, the top as a share of the canvas height.
var shafts = [...]struct {
	size, speed, alpha, top float64
}{
	{0.75, 7.0, 0.1, -0.15},
	{0.55, 11.0, 0.08, 0.25},
}

// aurora is the room's lights' geometry: where each sits (fractions of the canvas),
// how far it wanders and over how many seconds, its size against the canvas width,
// how bright it may get, and which of the Lights it carries. Two cool lights and a
// faint one in the flame's light: the room is cold throughout. The lights are the
// room's atmosphere — large, soft, bright enough to show through the glass and read
// as depth behind the panes.
var aurora = [...]struct {
	x, y, dx, dy, periodX, periodY, size, alpha float64
	light                                       func(Lights) Color
}{
	{0.22, 0.30, 0.12, 0.10, 137, 97, 0.95, 0.3, func(l Lights) Color { return l.Cool }},
	{0.80, 0.72, 0.10, 0.14, 113, 151, 0.9, 0.32, func(l Lights) Color { return l.Cool }},
	{0.55, 0.05, 0.16, 0.06, 173, 89, 0.7, 0.12, func(l Lights) Color { return l.Flame }},
}

// NewAtmosphere bakes the ground for a w×h canvas. top/bottom are the theme's
// background pair (top slightly lifted, bottom deeper). The lights start neutral
// until the theme's reach them through Light.
func NewAtmosphere(w, h int, top, bottom Color) *Atmosphere {
	a := &Atmosphere{ground: NewGround(w, h, top, bottom), w: w, h: h, sweep: NewSweep(sweepPeriod), Flame: flameBase}
	a.Light(Lights{Cool: Color{R: 96, G: 128, B: 190, A: 255}, Flame: Color{R: 94, G: 200, B: 255, A: 255}})
	return a
}

// FlameStrength is the flame's strength this frame: its rest strength breathing on a
// slow swell, flaring with the shared clock's episodes.
func (a *Atmosphere) FlameStrength() float64 {
	breath := 1 - flameSwell/2 + flameSwell/2*math.Sin(2*math.Pi*a.t/flameBreath)
	return a.Flame * breath * (1 + flameFlare*Flame().Strength())
}

// flamePalette is the flame's four lights from the room's two: the body the cool light
// deepened and, for its second tone, deepened toward violet; the tongues the flame's
// light and, for their second, that light leaning toward the cool one.
func (a *Atmosphere) flamePalette() FlamePalette {
	c, f := a.lights.Cool, a.lights.Flame
	return FlamePalette{
		Body:  Color{R: c.R / 4, G: c.G / 4, B: c.B / 2, A: 255},
		Body2: Color{R: c.R / 3, G: c.G / 5, B: c.B / 2, A: 255},
		Tip:   f,
		Tip2:  Lerp(f, c, 0.6),
	}
}

// Light sets the room's colors: the lights behind the glass.
func (a *Atmosphere) Light(l Lights) { a.lights = l }

// Update advances the drift (dt-based, frame-rate independent).
func (a *Atmosphere) Update(dt float64) {
	if dt <= 0 {
		return
	}
	a.t += dt
	a.sweep.Update(dt)
	a.Ember.Update(dt)
	a.Snow.Update(dt)
}

// LightX is where the room's moving light is now: the center and width of the shaft
// crossing the room, and whether it is in the room at all (never when the room is
// drawn dark).
func (a *Atmosphere) LightX() (x, w float64, on bool) {
	if a.Dark {
		return 0, 0, false
	}
	w = float64(a.w) * sweepWidth
	x = -w + a.sweep.Value()*(float64(a.w)+w) + w/2
	return x, w, x > -w/2 && x < float64(a.w)+w/2
}

// Draw paints the full atmosphere layer.
func (a *Atmosphere) Draw(c Canvas) {
	c.BlitSprite(a.ground, Rect{X: 0, Y: 0, W: a.w, H: a.h}, 1)
	if a.Dark {
		return
	}
	for i := range grids {
		g := &grids[i]
		col := Color{R: a.lights.Cool.R, G: a.lights.Cool.G, B: a.lights.Cool.B, A: g.alpha}
		offX := int(math.Mod(a.t*g.dx, float64(g.pitch)))
		offY := int(math.Mod(a.t*g.dy, float64(g.pitch)))
		for x := offX - g.pitch; x < a.w; x += g.pitch {
			c.FillRect(Rect{X: x, Y: 0, W: 1, H: a.h}, col)
		}
		for y := offY - g.pitch; y < a.h; y += g.pitch {
			c.FillRect(Rect{X: 0, Y: y, W: a.w, H: 1}, col)
		}
	}
	if k := a.FlameStrength(); k > 0 {
		c.Flame(Rect{X: 0, Y: 0, W: a.w, H: a.h}, a.t, k, a.flamePalette())
	}
	for i := range shafts {
		s := &shafts[i]
		d := int(s.size * float64(a.w))
		x := int(math.Mod(a.t*s.speed, float64(a.w+d))) - d
		c.BlitSpriteAdd(D().Shaft, Rect{X: x, Y: int(s.top * float64(a.h)), W: d, H: d}, s.alpha, a.lights.Cool)
	}
	glow := D().Glow
	for i := range aurora {
		l := &aurora[i]
		cx := float64(a.w) * (l.x + l.dx*math.Sin(2*math.Pi*a.t/l.periodX))
		cy := float64(a.h) * (l.y + l.dy*math.Sin(2*math.Pi*a.t/l.periodY))
		d := int(float64(a.w) * l.size)
		c.BlitSpriteAdd(glow, Rect{X: int(cx) - d/2, Y: int(cy) - d/2, W: d, H: d}, l.alpha, l.light(a.lights))
	}
	bw := int(float64(a.w) * sweepWidth)
	x := -bw + int(a.sweep.Value()*float64(a.w+bw))
	c.BlitSpriteAdd(D().Band, Rect{X: x, Y: 0, W: bw, H: a.h}, sweepAlpha, a.lights.Cool)
	a.Ember.Draw(c, Rect{X: 0, Y: 0, W: a.w, H: a.h}, D().Dot, a.lights.Cool, 1)
	a.Snow.Draw(c, Rect{X: 0, Y: 0, W: a.w, H: a.h}, D().Dot, a.lights.Cool, 1)
}
