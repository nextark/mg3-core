// Package pane holds the shadow-wall's panes: one small package per pane
// behind this narrow interface (PLAN.md D4). This package owns the
// interface plus the plumbing every pane shares: placement, theme, fonts,
// stale dimming (DESIGN §5) and formatting scratch.
package pane

import (
	"math"
	"strconv"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Pane is one rect of the wall (PLAN.md Architecture).
type Pane interface {
	ID() string
	Layout(r render.Rect, th config.Theme)
	Update(dt float64, view state.View)
	Draw(c render.Canvas)
}

// StaleDim is the DESIGN.md §5 stale luminance factor (~45%).
const StaleDim = 0.45

// Base is the shared pane plumbing. The stale transition is a 200 ms fade
// tween (DESIGN §4 status cross-fade) — a whole pane dimming is a large
// area luminance change and must never hard-flip (DESIGN §4).
//
// Stale affordance (M3.4 note, recorded): content fades to gray at ~45%
// luminance while the "STALE · nS" label stays undimmed in the warn tone
// so it remains legible from 3 m.
type Base struct {
	R       render.Rect
	Th      config.Theme
	Sans    *render.Font
	Mono    *render.Font
	Display *render.Font // display weight (NotoSans-Black by default)
	Value   *render.Font // bold value face (FiraCode-Bold by default)
	Buf     []byte       // formatting scratch; reused within one Draw call

	// Content marks a scene card (not chrome): its mid-gray content and
	// glass surface render muted, desaturated and dimmer than the header
	// (round 8's grayed-out treatment, generalized — DESIGN §0 "faded
	// hierarchy"). Semantic state colors keep their voice.
	Content bool

	stale  render.Tween // 0 = live, 1 = stale
	breath render.Pulse // the pane's one slow liveness loop (<= 0.5 Hz)
	light  roomLight    // where the room's moving light is this frame
	t      float64      // the pane's life clock: runs while it is live
	phase  float64      // the pane's stagger in [0,1), from its place on the wall

	ornamentSlot int // the pane's place in the card set's ornament order; -1 =
	// none (chrome and unassigned panes wear the string alone)
}

// The title glitch: once every glitchPeriod seconds the title glitches for glitchOn
// seconds, in three beats: under glitchSplit it splits into its chromatic echoes, two
// pixels to each side, and jitters a pixel on alternate ticks; under glitchFlip two of
// its glyphs cycle through scramble glyphs, a pixel up, in the accent; through the rest
// the echoes settle. The rule spark: once every sparkPeriod seconds a bright point runs
// the title rule in sparkRun seconds. Both land at the END of their period from the
// pane's own stagger, so a wall that has just started shows nothing for a good while
// and no two panes glitch together.
const (
	glitchPeriod = 29.0
	glitchOn     = 0.3
	glitchSplit  = 0.35
	glitchFlip   = 0.8
	sparkPeriod  = 41.0
	sparkRun     = 1.2
)

// Clock is the pane's life clock in seconds (frozen while stale).
func (b *Base) Clock() float64 { return b.t }

// titleGlitch reports whether the title glitches this frame, which glyph flips first
// and how far into the glitch the frame is, in [0,1) (see glitchSplit, glitchFlip).
func (b *Base) titleGlitch(n int) (glyph int, beat float64, on bool) {
	if n == 0 {
		return 0, 0, false
	}
	at := b.t + b.phase*glitchPeriod
	cycle := int(at / glitchPeriod)
	into := at - float64(cycle)*glitchPeriod
	if cycle == 0 || into < glitchPeriod-glitchOn {
		return 0, 0, false
	}
	return (cycle * 5) % n, (into - (glitchPeriod - glitchOn)) / glitchOn, true
}

// ruleSpark is the spark's position along the title rule in [0,1) while it runs.
func (b *Base) ruleSpark() (float64, bool) {
	at := b.t + b.phase*sparkPeriod
	cycle := int(at / sparkPeriod)
	into := at - float64(cycle)*sparkPeriod
	if cycle == 0 || into < sparkPeriod-sparkRun {
		return 0, false
	}
	return (into - (sparkPeriod - sparkRun)) / sparkRun, true
}

// roomLight is the room's one moving light as a pane sees it: its center and width in
// canvas px, and whether it is in the room now.
type roomLight struct {
	x, w float64
	on   bool
}

// RoomLight tells the pane where the room's moving light is this frame; the scene says
// so before it draws. The glass catches the light as it passes, the rim and the top
// highlight brighten under it, and the shadow leans away from it.
func (b *Base) RoomLight(x, w float64, on bool) { b.light = roomLight{x: x, w: w, on: on} }

// lit is how much of the room's light falls on the pane now (0 to 1) and where the
// light stands from the pane (-1 left to 1 right, 0 when there is no light).
func (b *Base) lit() (prox, dir float64) {
	if !b.light.on || b.light.w <= 0 {
		return 0, 0
	}
	cx := float64(b.R.X) + float64(b.R.W)/2
	off := b.light.x - cx
	reach := b.light.w/2 + float64(b.R.W)/2
	prox = 1 - math.Abs(off)/reach
	if prox < 0 {
		prox = 0
	}
	dir = -off / (4 * b.light.w)
	if dir < -1 {
		dir = -1
	}
	if dir > 1 {
		dir = 1
	}
	return prox, dir
}

// lightBand is where the pane's sheen band sits for the room's light, in SheenSweep's
// own travel (0 to 1), and whether the light is over the pane at all.
func (b *Base) lightBand() (float64, bool) {
	if !b.light.on {
		return 0, false
	}
	bw := float64(b.R.W) / 2
	t := (b.light.x - float64(b.R.X) + bw/2) / (float64(b.R.W) + bw)
	return t, t >= 0 && t <= 1
}

// NewBase returns Base with fonts bound and scratch pre-allocated (the
// draw path must not allocate — PLAN.md budget). Content is the default
// posture: scene cards render faded (see Tone). Chrome panes — which
// must stay the loudest layer on the wall — clear Content themselves.
func NewBase(sans, mono *render.Font) Base {
	return Base{Sans: sans, Mono: mono, Buf: make([]byte, 0, 96), Content: true,
		stale: render.NewTween(0), breath: render.NewPulse(0.18)}
}

// NewChrome is NewBase with the content fade off: chrome (header, slim
// footer ticker, alert band, event feed, pop-up cards) is the wall's
// loudest layer and must never fade behind the scene cards.
func NewChrome(sans, mono *render.Font) Base {
	b := NewBase(sans, mono)
	b.Content = false
	return b
}

// semantic reports whether c is one of the theme's glance colors —
// semantic state words, the hero mark and the stale label. These keep
// full voice in content panes (readable at 3 m — DESIGN §0) while the
// neutral palette around them is pushed back.
func (b *Base) semantic(c render.Color) bool {
	th := b.Th
	return c == th.OK || c == th.Active || c == th.Notable || c == th.Warn || c == th.Crit ||
		c == th.Stale || c == th.Hero
}

// Layout implements the Pane layout hook's storage half. A pane's place on the wall
// sets its stagger, so no two panes glitch or spark together.
func (b *Base) Layout(r render.Rect, th config.Theme) {
	b.R = r
	b.Th = th
	b.phase = float64(r.X+r.Y) / float64(r.X+r.Y+r.W+r.H+1)
}

// SetOrnamentSlot assigns the pane's place in the wall's ornament order: the
// scene sets it from the pane's index in the page (its position on the wall,
// the scene's own bookkeeping — not a hash of the rect, which cannot be made
// collision-free), or -1 for a pane that wears no ornament (chrome).
func (b *Base) SetOrnamentSlot(slot int) { b.ornamentSlot = slot }

// Advance steps the stale fade and the breathing loop for one frame. The motion
// freezes while stale (motion is liveness — a dead source is still).
func (b *Base) Advance(dt float64, isStale bool) {
	to := 0.0
	if isStale {
		to = 1
	}
	b.stale.Set(to, b.Th.Motion.Fade.Seconds())
	b.stale.Update(dt)
	if !isStale {
		b.breath.Update(dt)
		b.t += dt
	}
}

// SetValue wires the bold value face (header/instrument numerals).
func (b *Base) SetValue(f *render.Font) { b.Value = f }

// ValueFont is the bold numerals face (falls back to the data mono).
func (b *Base) ValueFont() *render.Font {
	if b.Value != nil {
		return b.Value
	}
	return b.Mono
}

// SetDisplay wires the display-weight font (heroes + display messages —
// the type roles: display = NotoSans-Black, data = mono, labels = sans).
func (b *Base) SetDisplay(f *render.Font) { b.Display = f }

// HeroFont is the display face for heroes (falls back to the label sans).
func (b *Base) HeroFont() *render.Font {
	if b.Display != nil {
		return b.Display
	}
	return b.Sans
}

// Breath returns the pane's slow liveness phase in [0,1].
func (b *Base) Breath() float64 { return b.breath.Value() }

// GlowScale is the halo strength for live values: 1 while fresh, fading
// to 0 as the pane dims (stale panes never glow — DESIGN §0).
func (b *Base) GlowScale() float64 { return 1 - b.stale.Value() }

// Halo returns the halo sprite only while strength is meaningful (stale
// panes must not glow — DESIGN §0 glow discipline).
func Halo(g *render.Sprite, strength float64) *render.Sprite {
	if strength <= 0.02 {
		return nil
	}
	return g
}

// StaleMix returns the live(0) → stale(1) fade progress.
func (b *Base) StaleMix() float64 { return b.stale.Value() }

// Tone maps a live semantic color to its stale appearance: desaturated to
// its own luma gray and dimmed to StaleDim luminance, interpolated by the
// fade so it is never a flip. Luma-based so dark surfaces darken (a flat
// gray tint would brighten them — wrong direction).
//
// Content panes additionally carry the faded-card treatment (round 8's
// grayed-out hero, generalized in round 10): everything except the
// semantic glance colors renders muted, desaturated and dimmer, so the
// cards read as background and the header keeps the stage.
func (b *Base) Tone(c render.Color) render.Color {
	if b.Content && !b.semantic(c) {
		c = render.Muted(c)
	}
	t := b.stale.Value()
	if t <= 0 {
		return c
	}
	return render.Lerp(c, render.SatDim(c, StaleDim), t)
}

// LabelColor is the stale label's color: the warn tone, undimmed (the M3.4
// legibility note). The slate stale color is what the dimmed content fades
// toward; on the glass it holds about 2:1 and could not be read from the couch,
// so the label that names a stale source speaks in the warn tone (operator
// 2026-11-25).
func (b *Base) LabelColor() render.Color { return b.Th.Warn }

// StaleText writes the "STALE · nS" affordance into buf. Never-published
// domains render "STALE · --" (zero-value, distinct from valid-empty).
func StaleText(buf []byte, st state.DomainStatus) []byte {
	buf = append(buf, 'S', 'T', 'A', 'L', 'E', ' ', 0xC2, 0xB7, ' ')
	if st.Level == state.LevelBad && st.Age == 0 {
		return append(buf, '-', '-')
	}
	return fmtAge(buf, st.Age.Seconds())
}

// fmtAge renders seconds as compact relative time ("12s", "3m", "2h", "6d").
func fmtAge(buf []byte, s float64) []byte {
	switch {
	case s < 60:
		buf = strconv.AppendInt(buf, int64(s), 10)
		return append(buf, 's')
	case s < 3600:
		buf = strconv.AppendInt(buf, int64(s/60), 10)
		return append(buf, 'm')
	case s < 86400:
		buf = strconv.AppendInt(buf, int64(s/3600), 10)
		return append(buf, 'h')
	default:
		buf = strconv.AppendInt(buf, int64(s/86400), 10)
		return append(buf, 'd')
	}
}

// AppendAge appends a relative age ("12s"/"3m"/"2h"/"6d") for time displays.
func AppendAge(buf []byte, seconds float64) []byte { return fmtAge(buf, seconds) }

// AppendHoldIn appends the countdown a held row carries: the queue's advisory
// earliest start in the same compact relative shape ("3m", "1h"), a floor of
// "0s" at zero and below (a bound already inside this second reads as due,
// never as a negative countdown).
func AppendHoldIn(buf []byte, seconds float64) []byte {
	if seconds < 0 {
		seconds = 0
	}
	return fmtAge(buf, seconds)
}

// ToneWith interpolates a live semantic color to its stale appearance
// (desaturated luma gray at StaleDim luminance) by mix in [0,1]. Used for
// per-region dim fades (e.g. the header's per-third staleness).
func ToneWith(th config.Theme, c render.Color, mix float64) render.Color {
	if mix <= 0 {
		return c
	}
	return render.Lerp(c, render.SatDim(c, StaleDim), mix)
}

// AppendClock appends a 24h "HH:MM" wall clock (relative display is used
// for ages; the clock is chrome).
func AppendClock(buf []byte, t time.Time) []byte {
	h, m, _ := t.Clock()
	if h < 10 {
		buf = append(buf, '0')
	}
	buf = strconv.AppendInt(buf, int64(h), 10)
	buf = append(buf, ':')
	if m < 10 {
		buf = append(buf, '0')
	}
	return strconv.AppendInt(buf, int64(m), 10)
}

// DrawPanelTitle draws the dense instrument title bar (DESIGN §0 floor 2):
// letterspaced label, hairline rule, status pip. Returns the body's top y.
func (b *Base) DrawPanelTitle(c render.Canvas, r render.Rect, title string,
	status render.Color, pipPulse float64) int {
	th := b.Th
	ts := th.TypeScale
	x := r.X + ts.Detail/2
	y := r.Y + ts.Detail/3
	label := b.Sans.Atlas(ts.Title)
	if label == nil {
		label = b.Sans.Atlas(ts.Detail)
	}
	render.DrawSpacedFit(c, label, title, x, y, 3,
		r.W-2*(ts.Detail/2)-ts.Detail-2*ts.Detail/2, b.Tone(th.TextDim))
	// Status pip at the right of the title row (toned; its aura only
	// glows while the pane is live).
	var glow *render.Sprite
	if pipPulse > 0 {
		glow = render.D().Core
	}
	render.LED(c, r.X+r.W-ts.Detail, y+ts.Detail/3, ts.Detail/2, b.Tone(status), pipPulse, glow)
	// Rule under the title row.
	ry := y + ts.Title + ts.Detail/4
	c.FillRect(render.Rect{X: x, Y: ry, W: r.W - 2*ts.Detail/2, H: 1}, b.Tone(th.Hairline))
	return ry + ts.Detail/2
}

// DrawAccentBar draws the panel's colored accent edge bar (DESIGN §0
// floor 4) along the panel's left edge.
func (b *Base) DrawAccentBar(c render.Canvas, r render.Rect, col render.Color) {
	col.A = 150
	c.FillRect(render.Rect{X: r.X, Y: r.Y + 2, W: 3, H: r.H - 4}, b.Tone(col))
}

// MetaFooter draws the dense meta line at the panel's foot, fitted to
// the pane width (round 7: meta ink never crosses the pane border —
// ellipsized truncation happens before ink placement).
func (b *Base) MetaFooter(c render.Canvas, r render.Rect, meta []byte) {
	atlas := b.Sans.Atlas(b.Th.TypeScale.Micro)
	if atlas == nil {
		atlas = b.Sans.Atlas(b.Th.TypeScale.Detail)
	}
	if atlas == nil {
		return
	}
	y := r.Y + r.H - atlas.LineHeight - b.Th.TypeScale.Detail/3
	render.DrawFitBytes(c, atlas, meta, r.X+b.Th.TypeScale.Detail/2, y,
		r.W-b.Th.TypeScale.Detail, b.Tone(render.Color{R: b.Th.TextDim.R, G: b.Th.TextDim.G, B: b.Th.TextDim.B, A: 200}))
}

// EmDash is the placeholder value for absent data (dense structure with
// honest holes — DESIGN §0 floor 4).
func EmDash() string { return "\u2014" }

// RowGap is the enforced minimum horizontal gap between a row's label
// and value columns (round 7 row-column discipline).
const RowGap = 12

// runeCount counts runes without allocating (draw-path safe).
func runeCount(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// SpacedWidth is the ink width of a letterspaced label (DrawSpaced's
// advance: glyph advances plus spacing between glyphs).
func SpacedWidth(a *render.Atlas, s string, spacing int) int {
	if a == nil {
		return 0
	}
	n := runeCount(s)
	if n == 0 {
		return 0
	}
	return a.MeasureString(s) + spacing*(n-1)
}

// DrawRow draws one label/value row with non-overlapping columns: the
// label at r.X, the value at the first of (value column, label end +
// RowGap) that fits — the value can never sit on the label. The value
// is ellipsized before ink placement to the row's right edge. Returns
// the y below the row. Allocation-free.
func (b *Base) DrawRow(c render.Canvas, r render.Rect, y int, label string,
	val []byte, valCol int, vcol render.Color, glow *render.Sprite, glowS float64) int {
	th := b.Th
	micro := b.Sans.Atlas(th.TypeScale.Micro)
	mono := b.Mono.Atlas(th.TypeScale.Detail)
	render.DrawSpaced(c, micro, label, r.X, y, 2, b.Tone(th.TextDim))
	lw := SpacedWidth(micro, label, 2)
	vx := valCol
	if vx < r.X+lw+RowGap {
		vx = r.X + lw + RowGap
	}
	maxW := r.X + r.W - vx
	if maxW < mono.LineHeight/2 {
		maxW = mono.LineHeight / 2
	}
	if len(val) == 0 {
		c.DrawText(mono, EmDash(), vx, y, b.Tone(th.TextDim))
	} else if glow != nil && glowS > 0 && mono.MeasureBytes(val) <= maxW {
		render.GlowTextBytes(c, mono, val, vx, y, b.Tone(vcol), glow, glowS)
	} else {
		render.DrawFitBytes(c, mono, val, vx, y, maxW, b.Tone(vcol))
	}
	return y + th.TypeScale.Detail + 8
}

// DrawMeterRow draws one label | meter | value row with enforced
// non-overlapping columns (round 7 row-column discipline): label at r.X,
// value right-aligned at r.X+r.W, and the meter strictly between them
// with RowGap gaps on both sides — a value can never sit on its bar.
// Returns the y below the row. Allocation-free.
func (b *Base) DrawMeterRow(c render.Canvas, r render.Rect, y int, label string,
	val []byte, frac float64, fill render.Color, glow *render.Sprite) int {
	th := b.Th
	ts := th.TypeScale
	lab := b.Sans.Atlas(ts.Detail)
	mono := b.Mono.Atlas(ts.Detail)
	render.DrawSpaced(c, lab, label, r.X, y, 3, b.Tone(th.TextDim))
	lw := SpacedWidth(lab, label, 3)
	vw := mono.MeasureBytes(val)
	vx := r.X + r.W - vw
	if vx < r.X+lw+2*RowGap {
		vx = r.X + lw + 2*RowGap
	}
	if barX := r.X + lw + RowGap; vx-RowGap > barX {
		render.BarMeter(c, render.Rect{X: barX, Y: y + 3, W: vx - RowGap - barX, H: ts.Detail / 2},
			frac, b.Tone(fill), b.Tone(th.Hairline), glow)
	}
	c.DrawTextBytes(mono, val, vx, y, b.Tone(fill))
	return y + ts.Detail + 8
}

// DrawLabeledMeter is the wall's one bar/meter primitive (round 4 hard
// rule: no unlabeled graphic at 3 m). Every bar carries a legible label,
// the current value in detail-tier type and a thick stroke; the fill's
// color is state semantics and always says what it means beside itself.
// Returns the y below the block. Allocation-free.
func (b *Base) DrawLabeledMeter(c render.Canvas, r render.Rect, label string,
	val []byte, frac float64, fill render.Color, glow *render.Sprite) int {
	th := b.Th
	ts := th.TypeScale
	micro := b.Sans.Atlas(ts.Micro)
	labelH := ts.Detail + 4

	// Label (letterspaced, dim) + current value (detail, legible). The
	// value column starts after the label's real ink + RowGap — never
	// on top of it (round 7: "FIELD RU0S" defect class).
	render.DrawSpaced(c, micro, label, r.X, r.Y, 2, b.Tone(th.TextDim))
	lw := SpacedWidth(micro, label, 2)
	vx := r.X + lw + RowGap
	if val != nil {
		c.DrawTextBytes(b.Mono.Atlas(ts.Detail), val, vx, r.Y-2, b.Tone(fill))
	}

	// Thick bar stroke (readable at 3 m) with glowing tip.
	by := r.Y + labelH
	bar := render.Rect{X: r.X, Y: by, W: r.W, H: 12}
	render.BarMeter(c, bar, frac, b.Tone(fill), b.Tone(th.Hairline), glow)
	return by + 12 + 6
}

// DrawBarLabel draws a small label beside a bare bar (for compact
// contexts where a full labeled meter cannot fit).
func (b *Base) DrawBarLabel(c render.Canvas, r render.Rect, label string, val []byte) {
	micro := b.Sans.Atlas(b.Th.TypeScale.Micro)
	render.DrawSpaced(c, micro, label, r.X, r.Y, 2, b.Tone(b.Th.TextDim))
	if len(val) > 0 {
		lw := SpacedWidth(micro, label, 2)
		vx := r.X + lw + RowGap
		if maxW := r.X + r.W - vx; maxW > 0 {
			render.DrawFitBytes(c, b.Mono.Atlas(b.Th.TypeScale.Detail), val,
				vx, r.Y-2, maxW, b.Tone(b.Th.Text))
		}
	}
}
