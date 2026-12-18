package pane

import "github.com/nextark/mg3-core/views/shadowwall/internal/render"

const (
	glassRadius = 18  // the panes' corner radius
	glassAlpha  = 188 // how much of the room's light the glass lets through
	glassShadow = 30  // how far a pane's shadow reaches into the room
	glassLight  = 84  // how far the light from above reaches down the glass
	sheenAlpha  = 0.2
)

// DrawGlass paints the pane's material under its content: a pane of cold glass
// floating over the room. Its shadow falls on the room around it, never under it, and
// leans away from the room's moving light; the glass itself is translucent, so the
// room behind it shows through, with a deep vertical gradient, a crisp hairline rim
// that catches the room's light, a brighter line along the top edge where the glass
// catches the light, a darker one along the bottom edge for its thickness. As the room's
// light passes behind the pane the rim and the highlight brighten and a band of it
// crosses the glass. lit marks a pane with something to say: a luminous rule along its
// top edge in the accent, breathing — the pane reads as lit glass, not a painted
// rectangle.
func (b *Base) DrawGlass(c render.Canvas, accent render.Color, lit bool) {
	r := b.R
	if r.Empty() {
		return
	}
	th := b.Th
	prox, dir := b.lit()
	render.ShadowAround(c, r, glassRadius, glassShadow, 0.7, dir)

	// The glass body: a deep vertical gradient from a light-catching top to a deep
	// bottom, so the pane reads as a solid slab of glass with depth, not a flat wash.
	// The top catches more light and the bottom sinks deeper, so the glass has a real
	// lit-to-dark height instead of reading flat.
	base := th.Surface
	base.A = glassAlpha
	top := render.Lerp(base, render.Color{R: 255, G: 255, B: 255, A: glassAlpha}, 0.16)
	bot := render.Lerp(base, render.Color{R: 0, G: 0, B: 0, A: glassAlpha}, 0.42)
	render.FillRoundGradient(c, r, glassRadius, b.Tone(top), b.Tone(bot))

	// The light from above: a soft band under the top edge where the glass catches it,
	// reaching further down the glass so the top of the pane glows.
	c.FillGradient(render.Rect{X: r.X + glassRadius, Y: r.Y + 2, W: r.W - 2*glassRadius, H: glassLight},
		render.Color{R: 255, G: 255, B: 255, A: 30}, render.Color{R: 255, G: 255, B: 255, A: 0})

	// The rim: a cool hairline that brightens toward the room's light, and a brighter
	// top edge where the light catches the glass's thickness.
	render.StrokeRoundRect(c, r, glassRadius, 1, b.Tone(render.Color{R: 255, G: 255, B: 255, A: uint8(60 + 90*prox)}))
	c.FillRect(render.Rect{X: r.X + glassRadius, Y: r.Y + 1, W: r.W - 2*glassRadius, H: 1},
		b.Tone(render.Color{R: 255, G: 255, B: 255, A: uint8(80 + 120*prox + 14*b.Breath())}))
	c.FillRect(render.Rect{X: r.X + glassRadius, Y: r.Y + r.H - 2, W: r.W - 2*glassRadius, H: 1},
		render.Color{R: 0, G: 0, B: 0, A: 120})

	// The sheen: a band of the room's light crossing the glass as it passes.
	if t, over := b.lightBand(); over {
		render.SheenSweep(c, r.Inset(1), t, render.D().Band, sheenAlpha*(1-b.StaleMix()))
	}

	if lit {
		// A luminous rule along the top edge in the accent, breathing: the lit pane
		// reads as a source of light from its top edge, not a painted rectangle. The
		// glow stays on the glass's own top edge — never a halo under the pane (the
		// shadow falls there, DESIGN §0), and never a bloom off the glass.
		rule := accent
		rule.A = uint8(190 + 65*b.Breath())
		c.FillRect(render.Rect{X: r.X + glassRadius, Y: r.Y + 1, W: r.W - 2*glassRadius, H: 2}, b.Tone(rule))
	}
}
