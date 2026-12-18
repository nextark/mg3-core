package render

import "math"

// Embers is a sparse layer of tiny points drifting up behind the glass: dust in the
// room's light, in the room's own cool color (DESIGN §0, the fifth pass: a little
// flame here and there, in the palette). Few, small and slow; allocation-free.
type Embers struct {
	phase [emberCount]float64
	t     float64
}

// emberCount is the particle budget (tested: never grows past the sparse bound).
const emberCount = 14

// Update advances the drift (dt-based). The first step spreads the embers over their
// rise, so they never start as one row at the foot of the wall.
func (e *Embers) Update(dt float64) {
	if e.t == 0 {
		for i := range e.phase {
			e.phase[i] = math.Mod(0.31+0.618*float64(i), 1)
		}
	}
	e.t += dt
	for i := range e.phase {
		e.phase[i] += dt * (0.014 + 0.005*float64(i%4)) // one rise a minute or so
		if e.phase[i] >= 1 {
			e.phase[i] -= 1
		}
	}
}

// Draw paints the embers as small discs of tint, each fading in and out over its
// rise, brightening a little on its own slow breath. They sit behind the glass, which
// takes most of their light: what reaches the room is a faint point that moves.
func (e *Embers) Draw(c Canvas, r Rect, dot *Sprite, tint Color, strength float64) {
	if dot == nil || strength <= 0.02 {
		return
	}
	for i := 0; i < emberCount; i++ {
		fi := float64(i)
		p := e.phase[i]
		across := math.Mod(0.07+0.618*fi, 1) + 0.025*math.Sin((e.t*0.11+fi)*2*math.Pi) // spread, swaying
		x := r.X + int(across*float64(r.W))
		y := r.Y + r.H - int(p*float64(r.H))
		fade := math.Sin(math.Pi * p)
		a := fade * (0.36 + 0.12*math.Sin((e.t*0.17+fi)*2*math.Pi)) * strength // under the room's contrast gate
		if a <= 0 {
			continue
		}
		size := 4 + i%3
		c.BlitSpriteTint(dot, Rect{X: x, Y: y, W: size, H: size}, a, tint)
	}
}
