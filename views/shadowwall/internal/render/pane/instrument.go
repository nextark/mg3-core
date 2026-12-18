package pane

import (
	"math"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The wall's shared instrument parts, so every live pane reads the same from
// across the room: a quiet tracked title, one fact right-aligned on the title row,
// label/value rows, a state pill.

// Pad is a pane's inner margin.
func (b *Base) Pad() int { return b.Th.TypeScale.Detail * 2 / 3 }

// glitchEcho is the alpha of a glitching title's chromatic echoes.
const glitchEcho = 150

// Title draws the pane's title row, the header of the card: the row's zone a shade
// lighter than the body, the tracked title, and a hairline rule across the pane under
// the row, so every card reads as a card with a head. Returns the body's top y.
func (b *Base) Title(c render.Canvas, r render.Rect, title string) int {
	pad := b.Pad()
	a := b.Sans.Atlas(b.Th.TypeScale.Title)
	top := b.TitleBottom(r)
	c.FillGradient(render.Rect{X: r.X + glassRadius, Y: r.Y + 2, W: r.W - 2*glassRadius, H: top - r.Y - 2},
		render.Color{R: 255, G: 255, B: 255, A: 12}, render.Color{R: 255, G: 255, B: 255, A: 0})
	col := b.Tone(b.Th.TextDim)
	x, y, maxW := r.X+pad, r.Y+pad/2, r.W-2*pad
	if glyph, beat, on := b.titleGlitch(len(title)); on && SpacedWidth(a, title, 3) <= maxW {
		tick := int(b.t * DecodeRate)
		jx := 0
		if beat < glitchSplit && tick%2 == 0 {
			jx = 1 // the title jitters a pixel on alternate ticks while it splits
		}
		// The echoes: cyan two pixels left, amber two right, at full while the title
		// splits and flips, settling through the last beat.
		echo := 1.0
		if beat >= glitchFlip {
			echo = (1 - beat) / (1 - glitchFlip)
		}
		cyan, amber := b.Tone(b.Th.Active), b.Tone(b.Th.Notable)
		cyan.A, amber.A = uint8(glitchEcho*echo), uint8(glitchEcho*echo)
		render.DrawSpacedFit(c, a, title, x-2+jx, y, 3, maxW, cyan)
		render.DrawSpacedFit(c, a, title, x+2+jx, y, 3, maxW, amber)
		if beat < glitchSplit || beat >= glitchFlip {
			render.DrawSpacedFit(c, a, title, x+jx, y, 3, maxW, col)
		} else {
			// The flip: two glyphs cycle through scramble glyphs, a pixel up, in the accent.
			pen, n := x, len(title)
			for i, ch := range title {
				if (i == glyph || i == (glyph+3)%n) && ch != ' ' {
					c.DrawGlyph(a, ScrambleGlyph(i, tick), pen, y-1, b.Tone(b.Th.Active))
					pen += GlyphAdvance(a, ch) + 3
					continue
				}
				pen += c.DrawGlyph(a, ch, pen, y, col) + 3
			}
		}
	} else {
		render.DrawSpacedFit(c, a, title, x, y, 3, maxW, col)
	}
	rule := render.Rect{X: r.X + pad/2, Y: top - pad/4, W: r.W - pad, H: 1}
	c.FillRect(rule, b.Tone(render.Color{R: 255, G: 255, B: 255, A: 28}))
	if p, on := b.ruleSpark(); on {
		// The spark: a bright point runs the rule once, left to right.
		w := rule.W / 6
		c.BlitSpriteAdd(render.D().Band, render.Rect{X: rule.X - w/2 + int(p*float64(rule.W)), Y: rule.Y - 1, W: w, H: 3},
			0.8*(1-b.StaleMix()), b.Th.Active)
	}
	// The season on the card (operator 2026-12-11, round six: "the sticker
	// is the same everywhere, it covers parts … make a nice christmas
	// atmosphere"): a string of warm light on the top edge and, on a scene
	// card, one ornament per card — a different one on every card, in the pad
	// corner under the string's last bulb, where no reading reaches (the
	// placement is proven in drawOrnament). Chrome (Content off) wears the
	// string alone.
	b.drawCardSeason(c, r)
	return top
}

// The card's season (operator 2026-12-11, round six: "the sticker is the same
// everywhere, it covers parts … make a nice christmas atmosphere"): a string of
// warm light on the card's top edge — small bulbs in the wall's own palette, the
// gold and the near-white silver, breathing with a floor and a glint crossing
// every ~9 s — and ONE ornament per card, never the same one on every card: each
// card of the set wears one of six kinds (gold five-point star, crystal flake,
// gold bauble, six-point crystal star, fir tree, warm white bauble), in the pad
// corner under the string's last bulb — the one zone no reading reaches (the
// proof is in drawOrnament). A stale card wears nothing at all (a dead source
// is still — DESIGN §5). A status surface (the alert band) wears the string
// but no ornament — it is a report, not a card to dress.
const (
	bulbHz = 0.11 // the string's slow breath
	// bulbBlinkHz is the ON/OFF blink: a bulb's light rises and falls on its own
	// clock and phase, so the string flickers like a real one with bulbs coming
	// and going (operator 2026-12-15: "they are not like turning on off nothing").
	// It sits at the photosensitivity cap (DESIGN §4, render.MaxPulseHz — nothing
	// may approach the 2-60 Hz danger band; 0.5 Hz is the slowest safe rate), so
	// the blink is a slow, visible pulse, never a strobe.
	bulbBlinkHz = 0.5
	// bulbFloor is how dim a bulb goes at the bottom of its blink: a real string's
	// bulb dims but never vanishes (a bulb that goes fully dark reads as a hole,
	// not a light), so the floor keeps it readable while the blink is obvious.
	bulbFloor = 0.28
	// bulbHalo is the glow's reach past the bulb's body: the wider the halo, the
	// more the bulb reads as a luminous thing from across the room (operator
	// 2026-12-15: make the colors pop). Kept within the bulb gap so a neighbour's
	// halo never reaches the next bulb's sprite (a cool halo over a warm neighbour
	// blends into the refused green gap — the census).
	bulbHalo      = 14
	cardShimmerHz = 1 / 9.0 // one glint crossing a card's string every ~9 s
	// cardStringSag is how far each swag dips at its middle. A real hung string
	// drapes in swags between its hooks (operator 2026-12-15: "ACTUALLY HANG UP
	// FUCKING CHRISTMAS DECORATION / NOT A HORIZONTAL 5 LIGHTS") — the wire hangs
	// from hooks and sags, and the bulbs DANGLE below the wire on sockets. The
	// swags dip into the title row on purpose: decoration drapes over the card,
	// and the bulbs are additive light (their cores clip to white over a
	// reading, which the census exempts as gray; their edges stay in the
	// palette's own hues). The dip is kept short enough that the bulbs' lower
	// edges do not reach the title glyphs' bottoms — a bulb edge blending a
	// reading into the refused green gap (hue 60–150°) is the census gate.
	cardStringSag = 20.0
	// bulbDrop is the socket: how far a bulb hangs below the wire. A real
	// string's bulbs dangle from the wire on a short socket, they do not sit
	// on it — this is what makes it read as decoration hung ON a string.
	bulbDrop = 6.0
)

// ornamentKind is the card's ornament: one of six kinds, picked from the card's
// place in the wall's card set (Base.ornamentSlot, set by the scene from the
// pane's index in the page). A coordinate hash of the rect cannot be made
// collision-free on this layout (recent and field share Y and nearly share X:
// every divisor I could find put them on the same kind), so the kind comes from
// the wall's own bookkeeping of who sits on it. A card always wears the same
// ornament, the way a real wall does. The kind is a sprite from the decor kit;
// the tint is the wall's palette (the warm amber, or the near-white silver).
type ornamentKind struct {
	sprite *render.Sprite
	warm   bool // the ornament reads in the warm amber, else in near-white
}

// ornamentSet is the wall's card set, in order: the six kinds, each card of the
// wall wearing a different one (the scene assigns each page pane its index).
var ornamentSet = [6]struct {
	sprite func(*render.Decor) *render.Sprite
	warm   bool
}{
	{func(d *render.Decor) *render.Sprite { return d.Star5 }, true},
	{func(d *render.Decor) *render.Sprite { return d.Flake }, false},
	{func(d *render.Decor) *render.Sprite { return d.Ball }, true},
	{func(d *render.Decor) *render.Sprite { return d.Star6 }, false},
	{func(d *render.Decor) *render.Sprite { return d.Tree }, true},
	{func(d *render.Decor) *render.Sprite { return d.Ball }, false},
}

func (b *Base) ornaments(d *render.Decor) ornamentKind {
	if b.ornamentSlot < 0 || b.ornamentSlot >= len(ornamentSet) {
		return ornamentKind{}
	}
	k := ornamentSet[b.ornamentSlot]
	return ornamentKind{sprite: k.sprite(d), warm: k.warm}
}

// DrawCardString paints only the card's light string on its top edge (no
// ornament): for the status surfaces that carry the season's trim without
// wearing a decoration.
func (b *Base) DrawCardString(c render.Canvas, r render.Rect) {
	if b.StaleMix() > 0.5 || r.Empty() {
		return
	}
	b.drawCardString(c, r)
}

// drawCardSeason is the card's season on its top edge: the light string and, on
// a scene card, the card's one ornament in the pad corner under the string (a
// different ornament on every card of the set, in a zone no reading reaches —
// see drawOrnament). A chrome pane (Content off — the feed) wears the string
// alone.
func (b *Base) drawCardSeason(c render.Canvas, r render.Rect) {
	if b.StaleMix() > 0.5 || r.Empty() {
		return
	}
	b.drawCardString(c, r)
	if b.Content {
		b.drawOrnament(c, r)
	}
}

// drawCardString paints the light string on the card's top edge so it HANGS like a
// real Christmas garland: a wire that sags in a deep swag between the corner radii,
// with the bulbs DANGLEING from it on short sockets (a real string's bulbs hang
// below the wire, they do not sit on it), the bulbs varying in shape along the
// string (round globe, C7/C9 teardrop, candle cone — a real string is never a row
// of identical dots), gold and warm-white in one warm family, each with a soft halo
// and a breathing floor (a string that dims to near-dark reads as not there), and a
// glint crossing the string on the card's own stagger. The sagging wire plus the
// dangling bulbs is what makes it read as a hung string rather than a ruled line of
// random dots (operator 2026-12-15: "the gerland still look like shit bre / its
// just a line with dots").
// drawCardString hangs the card's Christmas decoration: the wire drapes in SWAGS
// between hooks (operator 2026-12-15: "ACTUALLY HANG UP FUCKING CHRISTMAS
// DECORATION / NOT A HORIZONTAL 5 LIGHTS") — it hangs from a hook at the card's
// corners and dips cardStringSag px at each swag's middle, and the bulbs DANGLE
// below the wire on sockets, hanging DOWN like a real strung light. The bulbs
// cycle through three shapes (globe, teardrop, candle) in warm gold and warm
// white, each with a halo and a breathing floor, and a glint crosses the string
// on the card's own stagger. The swags dip into the title row on purpose:
// decoration drapes over the card, and the bulbs are additive light — their
// cores clip toward white over a reading (which the census exempts as gray) and
// their edges stay in the palette's own hues.
func (b *Base) drawCardString(c render.Canvas, r render.Rect) {
	d := render.D()
	th := b.Th
	stale := 1 - b.StaleMix()
	// The hooks: the wire hangs from a hook at each end and dips into swags
	// between them. Two swags on a wide card, one on a narrow one — the wire is
	// never a straight horizontal line.
	span := r.W - 2*(glassRadius+6)
	nswag := span / 260
	if nswag < 1 {
		nswag = 1
	}
	if nswag > 3 {
		nswag = 3
	}
	start := r.X + glassRadius + 6
	baseY := r.Y + 3
	// wireY is the wire's height at position x: within each swag, a parabola
	// level at the hooks and dipping cardStringSag at the swag's middle.
	wireY := func(x int) int {
		f := float64(x-start) / float64(span)
		if f < 0 {
			f = 0
		}
		if f > 1 {
			f = 1
		}
		u := math.Mod(f*float64(nswag), 1) // 0..1 within the swag
		return baseY + int(cardStringSag*4*u*(1-u))
	}
	// The wire: drawn segment by segment following the swags — the string the
	// bulbs hang on. ADDITIVE light (a thin warm disc per segment) at high alpha:
	// over a reading the wire's light clips toward white (which the census
	// exempts as gray) instead of src-over blending a warm wire into a cool glyph
	// edge into the refused green gap. Drawn first, then the bulbs dangle from it.
	wireCol := render.Lerp(th.Notable, th.TextDim, 0.45)
	wireCol.A = uint8(235 * stale)
	wireDot := render.D().Dot
	stepX := 4
	for x := start; x < start+span; x += stepX {
		ya := wireY(x)
		yb := wireY(x + stepX)
		if ya > yb {
			ya, yb = yb, ya
		}
		c.BlitSpriteAdd(wireDot, render.Rect{X: x - 1, Y: ya - 1, W: stepX + 3, H: yb - ya + 4}, 1.0, wireCol)
	}
	// The bulbs: hung along the wire, spaced ~56px, each on its own socket below
	// the curve at its x. The shapes cycle so no two neighbors match.
	type bulbShape struct {
		sprite *render.Sprite
		h      int
	}
	shapes := []bulbShape{
		{d.BulbRound, 22},
		{d.BulbDrop, 28},
		{d.BulbCone, 28},
		{d.BulbRound, 22},
		{d.BulbDrop, 28},
	}
	gap := 72
	nb := span / gap
	if nb < 4 {
		nb = 4
	}
	if nb > 14 {
		nb = 14
	}
	// The bulb palette: a festive multicolor string, every hue one the wall holds
	// AND reads SATURATED from across the room (operator 2026-12-15: "barely" —
	// the string must read COLORED at a glance, not washed out). Gold, warm-white,
	// teal, the SYS cool-blue and a cool-silver cycle along the string. Every hue
	// is one the census holds (warm/amber, cool, silver); a bulb is ADDITIVE
	// light, so over a reading its core clips toward white (census-exempt gray)
	// and over the dark indigo glass it shows its own hue. A saturated red is
	// deliberately absent: its low-alpha halo over the cool glass blends into the
	// refused magenta gap (hue 300-340°) at every alpha.
	palette := [5]render.Color{
		th.Notable,                             // gold (warm)
		render.Lerp(th.Hero, th.Notable, 0.55), // warm white
		th.Active,                              // teal (cool)
		th.Cool,                                // the SYS cool-blue
		render.Lerp(th.Cool, th.Text, 0.45),    // cool silver (closer to the cool blue, more saturated)
	}
	for i := 0; i <= nb; i++ {
		f := float64(i) / float64(nb)
		x := start + int(f*float64(span))
		y := wireY(x) // the wire's height at this bulb
		col := palette[i%len(palette)]
		sh := shapes[i%len(shapes)]
		// The glint: one bright point crossing the string on the card's own
		// stagger — the light catching the string as the room moves.
		shift := math.Mod(b.t*cardShimmerHz+b.phase*1.7, 1.4) - 0.2
		prox := 1 - math.Abs(f-shift)/0.14
		if prox < 0 {
			prox = 0
		}
		// The twinkle: each bulb breathes on its own clock and phase, so the
		// string shimmers alive — some bulbs burn bright, some dim, never all
		// together (the operator: make it pretty, not a marquee chase).
		tw := 0.62 + 0.38*math.Sin(2*math.Pi*bulbHz*b.t*1.7+float64(i)*2.3+b.phase*6.28)
		// The ON/OFF blink: each bulb's light rises and falls on its own clock and
		// phase (a bulb at the bottom of its blink is dim, at the top it is lit —
		// the operator: "they are not like turning on off nothing"). The blink and
		// the twinkle run on different frequencies, so they beat against each
		// other: the string never pulses in lockstep, it shimmers and flickers like
		// a real string of lights.
		blink := bulbFloor + (1-bulbFloor)*(0.5+0.5*math.Sin(2*math.Pi*bulbBlinkHz*b.t+float64(i)*1.7+b.phase*6.28))
		breath := tw + 0.3*prox*prox
		if breath > 1 {
			breath = 1
		}
		// The bulb DANGLES below the wire on its socket: the socket touches the
		// curve, the body hangs bulbDrop px down. A real strung light hangs DOWN.
		bh := sh.h
		bw := bh * 3 / 4 // the shapes are 3:4 (w:h)
		topY := y + int(bulbDrop)
		cy := topY + bh/2
		// The glow: a halo so the bulb reads as a luminous thing from across the
		// room (the operator: make the colors pop). It tracks the blink, so the
		// halo rises and falls with the bulb. Kept within the bulb gap so a
		// neighbour's halo never reaches the next bulb's sprite (a cool halo over a
		// warm neighbour blends into the refused green gap — the census).
		if g := (0.62*breath + 0.35*prox*prox) * blink * stale; g > 0.02 {
			hs := bh + bulbHalo
			c.BlitSpriteAdd(d.Glow, render.Rect{X: x - hs/2, Y: cy - hs/2, W: hs, H: hs}, g, col)
		}
		// The bulb itself: ADDITIVE light — a real bulb on a string is a light
		// source. Over a reading its core clips toward white (which the census
		// exempts as gray); over the dark glass it shows its own hue. The alpha
		// tracks the blink, so the bulb's light rises and falls with it.
		a := (0.55 + 0.45*breath + 0.2*prox*prox) * blink * stale
		if a > 1 {
			a = 1
		}
		c.BlitSpriteAdd(sh.sprite, render.Rect{X: x - bw/2, Y: topY, W: bw, H: bh}, a, col)
	}
}

// drawOrnament wears the card's one ornament in the card's TOP-RIGHT, in the pad
// corner under the string's last bulb — the zone no reading reaches, proven:
// (1) the title (left-aligned) ends at r.X+pad+width(title); (2) the right-aligned
// fact, stale tag and state pill end at r.X+r.W-pad (TitleFact/StaleTag/Pill),
// so the rightmost pad (22 px) of the title row is clear of them; (3) the row's
// hairline rule and everything below the title glyphs sit in that same pad. The
// ornament's 16 px body (x r.W−18..r.W−2, bottom r.Y+29) fits that 22 px and never
// overlaps a reading (the operator, round six: "it covers parts" — the first pass
// hung it over the title and let its top clip off the card's edge). It is SOLID
// (normal blend, like a real bauble) so it stands off the glass as a thing; the
// life is a breathing halo (the body never fades — an ornament that vanishes
// half the time reads as not there). A stale card wears nothing (DESIGN §5).
func (b *Base) drawOrnament(c render.Canvas, r render.Rect) {
	kind := b.ornaments(render.D())
	if kind.sprite == nil {
		return
	}
	a := 1.0 * (1 - b.StaleMix())
	if a <= 0.02 {
		return
	}
	col := b.Th.Notable
	if !kind.warm {
		col = render.Lerp(b.Th.Hero, b.Th.Cool, 0.7)
	}
	ss := 18 // reads from the seat (D21) while its left edge (r.W−24) stays clear of the right-aligned reading (r.W−pad−2 = r.W−24)
	sh := 18
	x := r.X + r.W - ss - 2 // right edge 2 px from the card's edge, inside the pad
	y := r.Y + 13           // top under the string's bulbs (r.Y+3); the body hangs in the clear pad
	// The twinkle: a soft halo that breathes on the card's own clock — the
	// ornament's light catching the room, tight enough not to wash a reading.
	breath := 0.5 + 0.5*math.Sin(2*math.Pi*(b.t*stickerHz+b.phase))
	c.BlitSpriteAdd(render.D().Glow, render.Rect{X: x - 4, Y: y - 4, W: ss + 8, H: sh + 8}, (0.25+0.5*breath)*a, col)
	// The ornament itself: SOLID (normal blend) so it stands off the glass
	// as a thing, not another light in the string.
	c.BlitSpriteTint(kind.sprite, render.Rect{X: x, Y: y, W: ss, H: sh}, a, col)
}

// stickerHz is how often a card's season breathes: one slow swell every ~7 s,
// each card on its own stagger so no two cards pulse together (the pane's
// phase from its place on the wall sets it).
const stickerHz = 1 / 7.0

// TitleBottom is the y under a pane's title row at r: where its body starts.
func (b *Base) TitleBottom(r render.Rect) int {
	pad := b.Pad()
	return r.Y + pad/2 + b.Sans.Atlas(b.Th.TypeScale.Title).LineHeight + pad/4
}

// TitleFact right-aligns one short fact on the title row, in at most five eighths
// of the pane so it can never reach the title.
func (b *Base) TitleFact(c render.Canvas, r render.Rect, fact []byte, col render.Color) {
	pad := b.Pad()
	a := b.Mono.Atlas(b.Th.TypeScale.Micro)
	title := b.Sans.Atlas(b.Th.TypeScale.Title)
	w := a.MeasureBytes(fact)
	if max := r.W * 5 / 8; w > max {
		w = max
	}
	render.DrawFitBytes(c, a, fact, r.X+r.W-pad-w, r.Y+pad/2+title.Ascent-a.Ascent, w, col)
}

// StaleTag is the undimmed stale label (DESIGN section 5) on the title row. It
// reports whether it drew, so a pane can skip its own fact.
func (b *Base) StaleTag(c render.Canvas, r render.Rect, st state.DomainStatus) bool {
	if st.Level == state.LevelFresh {
		return false
	}
	col := b.LabelColor()
	col.A = uint8(255 * b.StaleMix())
	b.TitleFact(c, r, StaleText(b.Buf[:0], st), col)
	return true
}

// KV draws one label/value row: dim label at x, value at valX fitted to right.
// The value never sits on its label. It returns the y below the row.
func (b *Base) KV(c render.Canvas, x, valX, right, y int, label string, val []byte, col render.Color) int {
	th := b.Th
	la := b.Sans.Atlas(th.TypeScale.Micro)
	va := b.Mono.Atlas(th.TypeScale.Micro)
	render.DrawSpaced(c, la, label, x, y, 2, b.Tone(th.TextDim))
	if end := x + SpacedWidth(la, label, 2) + RowGap; valX < end {
		valX = end
	}
	if len(val) == 0 {
		c.DrawText(va, EmDash(), valX, y, b.Tone(th.TextDim))
	} else {
		render.DrawFitBytes(c, va, val, valX, y, right-valX, col)
	}
	return y + la.LineHeight
}

// Pill draws a state word as a dot in its color and the word, right-aligned to right,
// on the row at y, fitted to maxW: the Field mode and the lead pane's ANSWERING read
// the same way (a filled capsule read as a button). live makes the dot breathe: the
// state is work going on, not a label.
func (b *Base) Pill(c render.Canvas, right, y, maxW int, word []byte, col render.Color, live bool) {
	a := b.Sans.Atlas(b.Th.TypeScale.Micro)
	size := b.Th.TypeScale.Micro / 3
	w := min(a.MeasureBytes(word), maxW-size-b.Pad()/2)
	if w <= 0 {
		return
	}
	x := right - w
	pulse := 0.0
	if live {
		pulse = (0.5 + 0.5*b.Breath()) * b.GlowScale()
	}
	render.LED(c, x-size-b.Pad()/2, y+(a.LineHeight-size)/2, size, b.Tone(col), pulse, Halo(render.D().Core, pulse))
	render.DrawFitBytes(c, a, word, x, y, w, b.Tone(col))
}

// FitFace is the largest of font's faces at or below maxPx whose text fits w, else
// the smallest it has: the caller's DrawFit ellipsizes what still cannot fit.
func FitFace(font *render.Font, text []byte, maxPx, w int) *render.Atlas {
	var last *render.Atlas
	for _, px := range font.Sizes() { // largest first
		if px > maxPx {
			continue
		}
		a := font.Atlas(px)
		last = a
		if a.MeasureBytes(text) <= w {
			return a
		}
	}
	return last
}
