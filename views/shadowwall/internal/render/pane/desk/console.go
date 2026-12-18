// Package desk is the Desk console: the live prices the operator trades and
// Desk's current read, from Desk's own terminal API (domain "market"). The
// operator, 2026-11-24: "put the BTC and the Zeck price in the top", "more like
// what I see in the web UI top right corner", "it needs to be readable from far
// away" — prices first and large, then the call, its targets and the frame.
package desk

import (
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// priceMaxPx caps the price face: the largest preloaded mono size that still
// leaves room for the call below it in the pane's slot.
const priceMaxPx = 90

// maxTargets is how many of the read's targets fit one line at detail size.
const maxTargets = 2

// Console renders the Desk market console.
type Console struct {
	pane.Base
	id     string
	m      state.Market
	stale  state.DomainStatus // the desk's prices and read (domain "market"): dims the pane
	health state.DomainStatus // Desk's own state (domain "desk"): named, never dims the prices
	desk   state.Desk         // what that state says: DOWN, DEGRADED, MIRROR STALE

	num  [32]byte // number scratch, reused so Draw never allocates
	wide [32]byte // the widest price, for the shared price face
}

// NewConsole builds the Desk console.
func NewConsole(id string, sans, mono *render.Font) *Console {
	return &Console{id: id, Base: pane.NewBase(sans, mono)}
}

// ID implements pane.Pane.
func (c *Console) ID() string { return c.id }

// Layout implements pane.Pane.
func (c *Console) Layout(r render.Rect, th config.Theme) { c.Base.Layout(r, th) }

// Update implements pane.Pane.
func (c *Console) Update(dt float64, view state.View) {
	c.stale = view.Status(view.Now, state.DomainMarket)
	c.health = view.Status(view.Now, state.DomainDesk)
	c.desk = view.Desk
	c.Base.Advance(dt, c.stale.Level != state.LevelFresh)
	c.m = view.Market
}

// dirColor is a direction's color: up active (cool), down notable (amber), none
// dim. Red stays the wall's alarm color (and red text fringes off-palette on the
// cool glass), so a falling market reads amber, never alarm.
func (c *Console) dirColor(dir string) render.Color {
	switch dir {
	case "up":
		return c.Th.Active
	case "down":
		return c.Th.Notable
	}
	return c.Th.TextDim
}

// drawArrow draws a direction as a filled triangle sized to the atlas's capital
// height (the wall's faces carry no arrow glyphs), or a dot with no direction,
// and returns its advance.
func drawArrow(cnv render.Canvas, a *render.Atlas, x, y int, dir string, col render.Color) int {
	if dir != "up" && dir != "down" {
		return cnv.DrawText(a, "\u00b7", x, y, col)
	}
	h := a.Ascent * 5 / 8
	if h < 6 {
		h = 6
	}
	top := y + a.Ascent - h // sits on the baseline like a capital
	for i := 0; i < h; i++ {
		row := i
		if dir == "down" {
			row = h - 1 - i
		}
		half := (row + 1) * 5 / 8
		cnv.FillRect(render.Rect{X: x + h*5/8 - half, Y: top + i, W: 2*half + 1, H: 1}, col)
	}
	return h*5/4 + 2
}

// appendPrice writes v with thousands separators; decimals by magnitude.
func appendPrice(dst, scratch []byte, v float64) []byte {
	dec := 2
	switch {
	case v >= 10000:
		dec = 0
	case v >= 1000:
		dec = 1
	}
	digits := strconv.AppendFloat(scratch[:0], v, 'f', dec, 64)
	intEnd := len(digits)
	for i, ch := range digits {
		if ch == '.' {
			intEnd = i
			break
		}
	}
	start := 0
	if len(digits) > 0 && digits[0] == '-' {
		dst = append(dst, '-')
		start = 1
	}
	for i := start; i < intEnd; i++ {
		if i > start && (intEnd-i)%3 == 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, digits[i])
	}
	return append(dst, digits[intEnd:]...)
}

// appendHorizon writes hours as "6h", or days as "3d" from a day and a half.
func appendHorizon(dst []byte, h float64) []byte {
	if h >= 36 {
		return append(strconv.AppendInt(dst, int64(h/24+0.5), 10), 'D')
	}
	return append(strconv.AppendInt(dst, int64(h+0.5), 10), 'H')
}

// Draw implements pane.Pane.
func (c *Console) Draw(cnv render.Canvas) {
	r := c.R
	if r.Empty() {
		return
	}
	cnv.Clip(r)
	th := c.Th
	rd := c.m.Read
	c.DrawGlass(cnv, th.Active, false)
	pad := c.Pad()
	x := r.X + pad
	right := r.X + r.W - pad
	w := right - x
	bottom := r.Y + r.H - pad/2
	y := c.Title(cnv, r, "Desk")
	expired := rd.Known && rd.HorizonH > 0 && rd.AgeS > rd.HorizonH*3600
	// The title row's fact, most important first: Desk DOWN (in the alarm color,
	// even while the desk is stale with it); the desk stale (the pane dims with it);
	// Desk's own state stale, named in the stale label's tone at full strength while
	// the live prices stay bright (operator 2026-11-25: a stale count with no name
	// was the only trace of it); Desk DEGRADED or its mirror stale; else the read's
	// age. A stale Desk state is never read for DOWN: its words are old.
	fresh := c.health.Level == state.LevelFresh
	switch {
	case fresh && c.desk.Hero == state.DeskHealthDown:
		v := pane.AppendAge(append(c.Buf[:0], "DOWN · "...), c.desk.HealthDownS)
		c.TitleFact(cnv, r, v, th.Crit)
	case c.StaleTag(cnv, r, c.stale):
	case !fresh:
		c.TitleFact(cnv, r, pane.StaleText(c.Buf[:0], c.health), c.LabelColor())
	case c.desk.Hero == state.DeskHealthDegraded:
		c.TitleFact(cnv, r, append(c.Buf[:0], "DEGRADED"...), c.LabelColor())
	case c.desk.Hero == state.DeskMirrorStale:
		c.TitleFact(cnv, r, append(c.Buf[:0], "MIRROR STALE"...), c.LabelColor())
	case rd.Known && rd.AgeS > 0:
		v := pane.AppendAge(append(c.Buf[:0], "READ "...), rd.AgeS)
		col := c.Tone(th.TextDim)
		if expired {
			v = append(v, " · OLD"...)
			col = c.Tone(th.Warn)
		}
		c.TitleFact(cnv, r, v, col)
	}

	label := c.Sans.Atlas(th.TypeScale.Micro)
	micro := c.Mono.Atlas(th.TypeScale.Micro)
	// One face for every price: the largest that fits the widest of them.
	wide := c.wide[:0]
	for _, q := range c.m.Quotes {
		if p := appendPrice(c.Buf[:0], c.num[:], q.Price); len(p) > len(wide) {
			wide = append(c.wide[:0], p...)
		}
	}
	price := pane.FitFace(c.Mono, wide, priceMaxPx, w)
	y += pad / 3
	for _, q := range c.m.Quotes {
		render.DrawSpaced(cnv, label, q.Symbol, x, y, 2, c.Tone(th.TextDim))
		if q.ChangeKnown {
			v := c.Buf[:0]
			if q.Change24h >= 0 {
				v = append(v, '+')
			}
			v = append(strconv.AppendFloat(v, q.Change24h, 'f', 2, 64), "% 24H"...)
			col := c.dirColor("up")
			if q.Change24h < 0 {
				col = c.dirColor("down")
			}
			cnv.DrawTextBytes(micro, v, right-micro.MeasureBytes(v), y, c.Tone(col))
		}
		y += label.LineHeight
		if price != nil {
			v := appendPrice(c.Buf[:0], c.num[:], q.Price)
			cnv.DrawTextBytes(price, v, x, y-price.LineHeight/8, c.Tone(th.Hero))
			y += price.LineHeight * 7 / 8
		}
	}
	if len(c.m.Quotes) == 0 {
		cnv.DrawText(label, "NO PRICES", x, y, c.Tone(th.TextDim))
		y += label.LineHeight
	}

	// the read: the call, its targets, the frame
	y += pad / 4
	cnv.FillRect(render.Rect{X: r.X + pad/2, Y: y, W: r.W - pad, H: 1},
		c.Tone(render.Color{R: 255, G: 255, B: 255, A: 28}))
	y += pad / 2
	detail := c.Sans.Atlas(th.TypeScale.Detail)
	if !rd.Known {
		cnv.DrawText(detail, "NO READ", x, y, c.Tone(th.TextDim))
		return
	}
	callCol := c.dirColor(rd.Dir)
	if expired {
		callCol = th.TextDim
	}
	// the call, as large as the slot allows (up to the strip face)
	v := c.Buf[:0]
	switch rd.Dir {
	case "up":
		v = append(v, "UP"...)
	case "down":
		v = append(v, "DOWN"...)
	default:
		v = append(v, "NO CALL"...)
	}
	if rd.Dir != "" && rd.PKnown {
		v = append(strconv.AppendInt(append(v, ' '), int64(rd.P*100+0.5), 10), '%')
	}
	call := pane.FitFace(c.Sans, v, th.TypeScale.Strip, w-th.TypeScale.Strip)
	if call == nil {
		call = detail
	}
	pen := x + drawArrow(cnv, call, x, y, rd.Dir, c.Tone(callCol)) + call.MeasureString(" ")/2
	pen += cnv.DrawTextBytes(call, v, pen, y, c.Tone(callCol))
	y += call.LineHeight
	// the targets, as large as they fit (up to the strip face)
	if rd.Dir != "" && len(rd.Targets) > 0 && y+detail.LineHeight <= bottom {
		t := append(c.Buf[:0], "TP "...)
		for i, p := range rd.Targets {
			if i == maxTargets {
				break
			}
			if i > 0 {
				t = append(t, " \u00b7 "...)
			}
			t = appendPrice(t, c.num[:], p)
		}
		face := pane.FitFace(c.Mono, t, th.TypeScale.Strip, w)
		if face == nil || face.LineHeight < micro.LineHeight {
			face = micro
		}
		render.DrawFitBytes(cnv, face, t, x, y, w, c.Tone(th.Text))
		y += face.LineHeight + pad/4
	}
	// the frame: the higher regime on one row, the lower on the next, in the
	// largest value face that fits the longer row
	tiers := c.tierFace(rd.Tiers, w)
	for _, higher := range [2]bool{true, false} {
		if y+tiers.LineHeight > bottom {
			return
		}
		pen = x
		space := tiers.MeasureString(" ")
		drew := false
		for _, t := range rd.Tiers {
			if t.Higher != higher {
				continue
			}
			drew = true
			col := c.Tone(c.dirColor(t.Dir))
			pen += cnv.DrawText(tiers, t.Label, pen, y, col)
			pen += drawArrow(cnv, tiers, pen+2, y, t.Dir, col) + space
		}
		if higher && rd.Dir != "" && rd.HorizonH > 0 && !expired {
			// how long the call is for, at the end of the higher regime's row
			hz := appendHorizon(append(c.Buf[:0], "FOR "...), rd.HorizonH)
			if hw := label.MeasureBytes(hz); pen+hw <= right {
				cnv.DrawTextBytes(label, hz, right-hw, y+tiers.Ascent-label.Ascent, c.Tone(th.TextDim))
			}
		}
		if drew {
			y += tiers.LineHeight
		}
	}
}

// tierFace is the largest value face in which every row of the frame fits w
// (labels, drawn arrows and gaps), down to the detail mono.
func (c *Console) tierFace(tiers []state.MarketTier, w int) *render.Atlas {
	font := c.ValueFont()
	for _, px := range font.Sizes() { // largest first
		if px > c.Th.TypeScale.Value {
			continue
		}
		a := font.Atlas(px)
		if rowWidth(a, tiers, true) <= w && rowWidth(a, tiers, false) <= w {
			return a
		}
	}
	return c.Mono.Atlas(c.Th.TypeScale.Detail)
}

// rowWidth is the drawn width of one frame row in atlas a (as Draw lays it out).
func rowWidth(a *render.Atlas, tiers []state.MarketTier, higher bool) int {
	h := a.Ascent * 5 / 8
	if h < 6 {
		h = 6
	}
	space := a.MeasureString(" ")
	n := 0
	for _, t := range tiers {
		if t.Higher == higher {
			n += a.MeasureString(t.Label) + 2 + h*5/4 + 2 + space
		}
	}
	if n > 0 {
		n -= space // no gap after the last
	}
	return n
}
