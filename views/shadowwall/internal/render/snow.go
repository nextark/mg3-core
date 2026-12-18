package render

import "math"

// Snow is the wall's seasonal breath (operator 2026-12-11: "a little xmas
// spirit"): a layer of small points drifting DOWN behind the glass, the
// ember pattern turned over — dust settling through the room's light instead of
// rising in it. Small and slow; allocation-free; the tint is the room's
// own (the cool light), so the snow reads as the room's light made visible,
// never as a decoration the palette does not hold (DESIGN §0).
type Snow struct {
	phase [snowCount]float64
	sway  [snowCount]float64
	t     float64
}

// snowCount is the particle budget (tested: never grows past the sparse bound).
const snowCount = 140

// Update advances the fall (dt-based). The first step spreads the flakes over
// their fall, so they never start as one row at the top of the wall.
func (s *Snow) Update(dt float64) {
	if s.t == 0 {
		for i := range s.phase {
			s.phase[i] = math.Mod(0.41+0.618*float64(i), 1)
			s.sway[i] = math.Mod(0.27+0.754*float64(i), 1) * 2 * math.Pi
		}
	}
	s.t += dt
	for i := range s.phase {
		s.phase[i] += dt * (0.03 + 0.011*float64(i%4)) // one fall in ~30 s
		if s.phase[i] >= 1 {
			s.phase[i] -= 1
		}
	}
}

// Draw paints the flakes as small discs of tint, each fading in at the top and
// out at the bottom over its fall, swaying gently on its own slow sine. They
// sit behind the glass, which takes most of their light: what reaches the room
// is a faint point that moves.
func (s *Snow) Draw(c Canvas, r Rect, dot *Sprite, tint Color, strength float64) {
	if dot == nil || strength <= 0.02 {
		return
	}
	for i := 0; i < snowCount; i++ {
		fi := float64(i)
		p := s.phase[i]
		across := math.Mod(0.13+0.618*fi, 1) + 0.04*math.Sin(s.t*0.09+s.sway[i]) // spread, swaying
		x := r.X + int(across*float64(r.W))
		y := r.Y + int(p*float64(r.H))
		fade := math.Sin(math.Pi * p) // in at the top, out at the bottom
		a := fade * (0.85 + 0.15*math.Sin(s.t*0.13+s.sway[i])) * strength
		if a <= 0 {
			continue
		}
		size := 5 + i%5
		c.BlitSpriteTint(dot, Rect{X: x, Y: y, W: size, H: size}, a, tint)
	}
}

// SnowFront is the season moved up front (operator 2026-12-11: "you could put
// the snow up front"): a NEAR layer of fewer, bigger, faster flakes drawn in
// FRONT of the panes, the way real snow reads when it is close to the eye —
// the far layer keeps its slow fall behind the glass, this one crosses the
// room. Same tint (the room's own light made visible, never a hue the palette
// does not hold), same allocation-free discipline; the glass is untouched.
type SnowFront struct {
	phase [snowFrontCount]float64
	sway  [snowFrontCount]float64
	t     float64
}

// snowFrontCount is the near layer's particle budget: a full room's snowfall
// — enough that the wall visibly whites over and the falling is unmistakable
// from across the room (the operator: "put the snow up front").
const snowFrontCount = 140

// Update advances the near fall (dt-based, frame-rate independent). The first
// step spreads the flakes over their fall, as the far layer does.
func (s *SnowFront) Update(dt float64) {
	if s.t == 0 {
		for i := range s.phase {
			s.phase[i] = math.Mod(0.53+0.618*float64(i), 1)
			s.sway[i] = math.Mod(0.31+0.754*float64(i), 1) * 2 * math.Pi
		}
	}
	s.t += dt
	for i := range s.phase {
		s.phase[i] += dt * (0.055 + 0.02*float64(i%3)) // one near fall in ~18 s
		if s.phase[i] >= 1 {
			s.phase[i] -= 1
		}
	}
}

// Draw paints the near flakes as CRISP snowflake crystals in front of the
// glass — the operator's word for the first pass was "blobs" (big soft discs),
// so the flake is now a thin six-armed crystal (D().Flake), tinted toward
// white, with only a faint halo of the room's light around it: it glows in
// the air but reads as a flake, not a smear of light. Sizes vary 14–24 px
// (the near flakes are the ones you see); each fades in at the top and out at
// the bottom over its fall, swaying on its own slow sine. Allocation-free:
// both sprites are built once at init.
func (s *SnowFront) Draw(c Canvas, r Rect, d *Decor, tint Color, strength float64) {
	if d == nil || d.Flake == nil || strength <= 0.02 {
		return
	}
	white := Color{R: 242, G: 246, B: 255, A: 255}
	for i := 0; i < snowFrontCount; i++ {
		fi := float64(i)
		p := s.phase[i]
		across := math.Mod(0.05+0.618*fi, 1) + 0.08*math.Sin(s.t*0.15+s.sway[i]) // spread, swaying wider up close
		x := r.X + int(across*float64(r.W))
		y := r.Y + int(p*float64(r.H))
		fade := math.Sin(math.Pi * p) // in at the top, out at the bottom
		a := fade * (0.9 + 0.1*math.Sin(s.t*0.2+s.sway[i])) * strength
		if a <= 0.05 {
			continue
		}
		size := 14 + i%3*5 // 14..24 px: a crystal that reads across the room
		// The halo first: a soft breath of the room's own light around the
		// crystal, so the flake glows in the air — the faint part of the
		// earlier "blob" the room actually keeps.
		c.BlitSpriteAdd(d.Glow, Rect{X: x - size*2/3, Y: y - size*2/3, W: size * 4 / 3, H: size * 4 / 3}, a*0.28, tint)
		// The flake itself: the crisp white crystal on top.
		c.BlitSpriteAdd(d.Flake, Rect{X: x - size/2, Y: y - size/2, W: size, H: size}, a, white)
	}
}
