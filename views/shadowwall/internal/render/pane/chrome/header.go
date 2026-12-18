// Package chrome is the persistent wall chrome: the header rail (SYS + card-a + card-b
// instruments), the alert pane and the event feed. Chrome draws on every page and
// never fades behind the scene panes.
package chrome

import (
	"math"
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// histEvery is the cadence of the per-third sparkline tails.
const histEvery = 0.25

// The tremor: a gauge at tremorFrom of its share or more shakes by up to tremorPx, the
// shake growing to full at 100 %, on two incommensurate frequencies so it never reads
// as a tick (operator: a ring at ninety or more vibrates a little, the card chewing).
// A region of a hundred pixels moving a pixel is far inside the §4 caps.
const (
	tremorFrom = 0.9
	tremorPx   = 1.6
	tremorHzX  = 8.3
	tremorHzY  = 11.7
)

// The ripple: a gauge past tremorFrom sends a ring outward every ripplePeriod seconds,
// each taking rippleDur to fade (under 0.5 Hz, DESIGN §4). The flash: a measure that
// changes brightens toward white and settles in flashDur seconds.
const (
	ripplePeriod = 2.6
	rippleDur    = 1.4
	flashDur     = 0.5
)

// The spark: a bright point runs the rail's top rules end to end every sparkPeriod
// seconds in sparkRun seconds. The echo: for the first echoSpan of a number's flash it
// is drawn a pixel left in the accent and a pixel right in amber under itself, a
// chromatic split, gone as it settles.
const (
	sparkPeriod = 20.0
	sparkRun    = 1.4
	echoSpan    = 0.4
)

// tints are the per-third identity tints, so the three instruments are told apart
// at a glance: SYS the theme's cool, the first card its accent, the second card a
// silver between the cool and the text. The rail is the only place they live.
func tints(th config.Theme) [3]render.Color {
	return [3]render.Color{th.Cool, th.Active, render.Lerp(th.Cool, th.Text, 0.8)}
}

// inkTint is how much of its identity tint a third's read text carries (the label,
// the numbers pair, the units); the rest is the theme's text. The cool tint alone
// holds about 3.5:1 on the rail, under DESIGN §1's floor; at this share the SYS ink
// holds 7:1, the primary floor, and every third still reads in its own hue.
const inkTint = 0.42

// ink is a third's read color: its identity tint carried in the theme's text.
func ink(th config.Theme, tint render.Color) render.Color {
	return render.Lerp(th.Text, tint, inkTint)
}

const railRadius = 20

// Header is the rail: one instrument per third. Each third carries a segmented ring
// gauge with its number inside, the identity label with what the card has loaded
// beside it, the two numbers worth glancing for, and its measure, the biggest number
// in the third: a GPU's measured rate of what it has loaded (the hosts domain's rule,
// so a generation of a model since unloaded says nothing about the card today), the
// host's load for SYS. A card held with no model loaded names its holder where the
// rate would be. Everything on it he reads is in the theme's text or a third's ink,
// never the dim text: the rail is read from across the room (operator 2026-11-25).
// It carries no freshness word: a stale source is named on its own pane and in the
// feed (adapt.EventTracker), never counted here. An opaque plane, never glass: it
// stays the loudest thing on the wall. While any alert is BAD its top rule turns red
// end to end, the cue that reads from across the room.
type Header struct {
	pane.Base
	id           string
	cardA, cardB string
	mix          [3]render.Tween // per-third stale fades (no flip)
	rateMix      [3]render.Tween // the measure's source fading (the hosts domain)
	gauge        [3]render.Tween // ring fractions
	measure      [3]render.Tween // the measure rolls to each new value
	hist         float64
	tails        [3]render.History

	thirds [3]headerThird // composed per frame without allocating
	nbuf   [24]byte       // the rolling measure, formatted per frame
	gbuf   [24]byte       // the measure with a glyph scrambled, while it glitches
	alarm  bool
	t      float64 // the tremor's and the ripple's clock
	flash  [3]float64
	last   [3]float64
	seen   [3]bool
}

// headerThird is one instrument's composed text.
type headerThird struct {
	Label string
	val   [32]byte
	valN  int
	// The temperature inside val (where, how long) and the reading: it carries its
	// own heat color.
	tempAt, tempN int
	temp          float64
	tag           [32]byte // beside the label: what the card has loaded
	tagN          int
	ring          [8]byte
	ringN         int
	// The measure: a number the pane rolls to, or a word in the number's place (the
	// holder of a card with no model), or an em dash; and its unit.
	num    float64
	hasNum bool
	word   [24]byte
	wordN  int
	holder bool // the word names the card's holder (read), not an absent rate (an em dash)
	unit   [12]byte
	unitN  int
}

// Val is the numbers pair: SYS "41.0G·55°", a GPU "54°·214W" (the mono cell spaces the dot).
func (t *headerThird) Val() []byte { return t.val[:t.valN] }

// Tag is what the card has loaded, or the phase of the lease holding it with nothing
// loaded; empty while nothing is reported.
func (t *headerThird) Tag() []byte { return t.tag[:t.tagN] }

// Ring is the text inside the gauge.
func (t *headerThird) Ring() []byte { return t.ring[:t.ringN] }

// Word is what stands in the measure's place when it has no number.
func (t *headerThird) Word() []byte { return t.word[:t.wordN] }

// Measure is the third's number and whether it has one.
func (t *headerThird) Measure() (float64, bool) { return t.num, t.hasNum }

// Unit is the measure's unit: T/S, LOAD, none for a holder's name.
func (t *headerThird) Unit() []byte { return t.unit[:t.unitN] }

// NewHeader builds the rail. cardA/cardB are the GPU card ids for the second and
// third thirds (layout options, default "card-a"/"card-b").
func NewHeader(id string, sans, mono *render.Font, cardA, cardB string) *Header {
	if cardA == "" {
		cardA = "card-a"
	}
	if cardB == "" {
		cardB = "card-b"
	}
	return &Header{id: id, Base: pane.NewChrome(sans, mono), cardA: cardA, cardB: cardB}
}

// ID implements pane.Pane.
func (h *Header) ID() string { return h.id }

// Layout implements pane.Pane.
func (h *Header) Layout(r render.Rect, th config.Theme) { h.Base.Layout(r, th) }

// Update implements pane.Pane.
func (h *Header) Update(dt float64, view state.View) {
	h.t += dt
	h.alarm = alarmed(view)
	composeThirds(view, h.cardA, h.cardB, &h.thirds)

	fade := h.Th.Motion.Fade.Seconds()
	tw := h.Th.Motion.Tween.Seconds()
	sysStale := view.Status(view.Now, state.DomainSystem).Level != state.LevelFresh
	gpuStale := view.Status(view.Now, state.DomainGPU).Level != state.LevelFresh
	hostsStale := view.Status(view.Now, state.DomainHosts).Level != state.LevelFresh
	a, aOK := findCard(view, h.cardA)
	b, bOK := findCard(view, h.cardB)
	for i, stale := range [3]bool{sysStale, gpuStale || !aOK, gpuStale || !bOK} {
		h.mix[i].SetEased(b2f(stale), fade, render.EaseInOutCubic)
		h.mix[i].Update(dt)
	}
	for i, stale := range [3]bool{sysStale, hostsStale, hostsStale} {
		h.rateMix[i].SetEased(b2f(stale), fade, render.EaseInOutCubic)
		h.rateMix[i].Update(dt)
	}
	for i, frac := range [3]float64{view.System.CPUPct / 100, a.UtilPct / 100, b.UtilPct / 100} {
		h.gauge[i].Set(clamp01(frac), tw)
		h.gauge[i].Update(dt)
	}
	for i := range h.thirds {
		if num, ok := h.thirds[i].Measure(); ok {
			h.measure[i].Set(num, tw)
			h.measure[i].Update(dt)
			if h.seen[i] && num != h.last[i] {
				h.flash[i] = 1 // a new reading: the number flashes
			}
			h.last[i], h.seen[i] = num, true
		}
		h.flash[i] = max(0, h.flash[i]-dt/flashDur)
	}
	h.hist += dt
	for h.hist >= histEvery {
		h.hist -= histEvery
		h.tails[0].Push(view.System.CPUPct)
		if aOK {
			h.tails[1].Push(trackValue(a))
		}
		if bOK {
			h.tails[2].Push(trackValue(b))
		}
	}
}

// alarmed reports whether any alert stands BAD: the rail's top rule turns red.
func alarmed(view state.View) bool {
	for i := range view.Alerts.Items {
		if view.Alerts.Items[i].Severity == state.SeverityBad {
			return true
		}
	}
	return false
}

// composeThirds fills the three instruments' text. Allocation-free.
func composeThirds(view state.View, cardA, cardB string, out *[3]headerThird) {
	s := view.System
	sys := &out[0]
	sys.Label = "SYS"
	v := strconv.AppendFloat(sys.val[:0], float64(s.MemUsed)/(1<<30), 'f', 1, 64)
	v = append(v, 'G', 0xC2, 0xB7)
	sys.tempAt = len(v)
	v = strconv.AppendFloat(v, s.CPUTempC, 'f', 0, 64)
	v = append(v, 0xC2, 0xB0)
	sys.tempN = len(v) - sys.tempAt
	sys.temp = s.CPUTempC
	sys.valN = len(v)
	sys.tagN = 0
	sys.ringN = len(appendPct(sys.ring[:0], s.CPUPct))
	sys.num, sys.hasNum, sys.wordN = s.Load1, true, 0
	sys.unitN = len(append(sys.unit[:0], "LOAD"...))

	for i, id := range [2]string{cardA, cardB} {
		g, _ := findCard(view, id)
		host, reported := findHost(view, id)
		t := &out[i+1]
		t.Label = id
		v := strconv.AppendFloat(t.val[:0], g.TempC, 'f', 0, 64)
		v = append(v, 0xC2, 0xB0)
		t.tempAt, t.tempN, t.temp = 0, len(v), g.TempC
		v = append(v, 0xC2, 0xB7)
		v = strconv.AppendFloat(v, g.PowerW, 'f', 0, 64)
		v = append(v, 'W')
		t.valN = len(v)
		t.ringN = len(appendPct(t.ring[:0], g.UtilPct))
		t.tagN = len(appendUpper(t.tag[:0], host.Model))
		if host.Render {
			// A render job runs the card (core/control/queue/PLAN.md C.6): the executor's
			// name is the tag (worker, on top, in the theme's text) and the model
			// it runs stands where the rate would be (operator 2026-12-10: "worker
			// on top, the model where tok/s is").
			t.tagN = len(appendUpper(t.tag[:0], host.Holder))
		} else if reported && host.Model == "" {
			t.tagN = len(append(t.tag[:0], "NONE LOADED"...)) // the report lists nothing on this card
		}
		composeMeasure(t, host)
	}
}

// composeMeasure decides a GPU third's measure: the rate of what the card has loaded;
// a render job's model takes the rate's place (RENDER-MODEL-2, RENDER-MODEL, RENDER-MODEL-3 in the rate's
// face, the job's own unit IT/S or S/IT beside it, no number — the steps are the
// queue pane's), the executor's name being the tag (operator 2026-12-10);
// a card held with nothing loaded names its holder where the rate would be, and the
// lease's phase (ACTIVE while the holder works the card, PARKED while it idles) takes
// the tag's place beside the label, the truth the gateway has of a holder whose rate
// it never sees; else an em dash where the rate would be.
func composeMeasure(t *headerThird, host state.HostCard) {
	t.num, t.hasNum, t.wordN, t.holder = host.TokPerSec, host.HasPace, 0, false
	t.unitN = len(append(t.unit[:0], "T/S"...))
	switch {
	case host.Render:
		t.hasNum = false
		t.unitN = 0
		if host.Model != "" {
			t.wordN = len(appendUpper(t.word[:0], host.Model))
			t.holder = true // read like the holder's name: the theme's text, never the dim
		}
		if host.HasPace && host.RateUnit != "" {
			t.unitN = len(appendUpper(t.unit[:0], host.RateUnit))
		}
	case host.Model == "" && host.Holder != "":
		t.wordN = len(appendUpper(t.word[:0], host.Holder))
		t.holder = true
		t.unitN = 0
		t.tagN = len(appendUpper(t.tag[:0], host.Phase))
	case host.HasPace:
	default:
		t.wordN = len(append(t.word[:0], pane.EmDash()...))
	}
}

// appendUpper appends s upper-cased (ASCII letters; the ids and holders the gateway
// names are ASCII) without allocating.
func appendUpper(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// appendPct is the number inside a ring: the ring already says it is a share.
func appendPct(b []byte, pct float64) []byte {
	return strconv.AppendFloat(b, pct, 'f', 0, 64)
}

// trackValue is a GPU tail's series: its load, always live.
func trackValue(g state.GPUCard) float64 { return g.UtilPct }

// thirdRect is one instrument's slot: the rail in three.
func (h *Header) thirdRect(i int) render.Rect {
	w := h.R.W / 3
	return render.Rect{X: h.R.X + i*w, Y: h.R.Y, W: w, H: h.R.H}
}

// railFill is the rail's opaque plane, a step above the panes' glass.
func railFill(th config.Theme) render.Color {
	c := render.Lerp(th.Surface, render.Color{R: 255, G: 255, B: 255, A: 255}, 0.08)
	c.A = 255
	return c
}

// ladderFace is the value ladder's face at step (largest first), the last face when
// the ladder is shorter. The measure takes the second step and the numbers pair the
// third, so the rate reads biggest in its third.
func ladderFace(font *render.Font, step int) int {
	s := font.Sizes()
	if step >= len(s) {
		step = len(s) - 1
	}
	return s[step]
}

// Draw implements pane.Pane.
func (h *Header) Draw(c render.Canvas) {
	r := h.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := h.Th
	render.ShadowUnder(c, r, render.D().Shadow, 10)
	render.FillRoundRect(c, r, railRadius, railFill(th))
	c.FillGradient(render.Rect{X: r.X + railRadius, Y: r.Y + 1, W: r.W - 2*railRadius, H: r.H / 3},
		render.Color{R: 255, G: 255, B: 255, A: 12}, render.Color{R: 255, G: 255, B: 255, A: 0})
	render.StrokeRoundRect(c, r, railRadius, 1, render.Color{R: 255, G: 255, B: 255, A: 26})

	tints := tints(th)
	for i := range h.thirds {
		h.drawThird(c, i, tints[i])
	}

	// The top rule: each third's identity, or one red line end to end in alarm.
	y := r.Y + 1
	if h.alarm {
		c.FillRect(render.Rect{X: r.X + railRadius, Y: y, W: r.W - 2*railRadius, H: 3}, th.Crit)
	} else {
		for i := range h.thirds {
			t := h.thirdRect(i)
			col := pane.ToneWith(th, tints[i], h.mix[i].Value())
			c.FillRect(render.Rect{X: t.X + railRadius, Y: y, W: t.W - 2*railRadius, H: 2}, col)
		}
	}
	if into := math.Mod(h.t, sparkPeriod); into < sparkRun {
		p := render.EaseInOutCubic(into / sparkRun)
		w := r.W / 12
		c.BlitSpriteAdd(render.D().Band, render.Rect{X: r.X - w/2 + int(p*float64(r.W)), Y: y - 1, W: w, H: 4},
			0.9, th.Hero)
	}
}

// The number glitch: every numGlitchPeriod seconds a third's measure glitches for
// numGlitchOn seconds, the thirds staggered by a third of the period, never in the
// first period.
const (
	numGlitchPeriod = 23.0
	numGlitchOn     = 0.25
)

// numberGlitch reports whether third i's measure glitches this frame and how far into
// the glitch the frame is, in [0,1).
func (h *Header) numberGlitch(i int) (float64, bool) {
	at := h.t + float64(i)/float64(len(h.thirds))*numGlitchPeriod
	cycle := int(at / numGlitchPeriod)
	into := at - float64(cycle)*numGlitchPeriod
	if cycle == 0 || into < numGlitchPeriod-numGlitchOn {
		return 0, false
	}
	return (into - (numGlitchPeriod - numGlitchOn)) / numGlitchOn, true
}

// tempRamp is the third's temperature heat: the host's CPU for SYS, a card's otherwise.
func (h *Header) tempRamp(i int) pane.HeatRamp {
	if i == 0 {
		return pane.CPUTempRamp(h.Th)
	}
	return pane.GPUTempRamp(h.Th)
}

// tremor is the gauge's shake at share frac: nothing below tremorFrom, up to tremorPx
// at full, on two frequencies that never align.
func (h *Header) tremor(frac float64) (int, int) {
	if frac < tremorFrom {
		return 0, 0
	}
	amp := tremorPx * (frac - tremorFrom) / (1 - tremorFrom)
	if amp > tremorPx {
		amp = tremorPx
	}
	return int(math.Round(amp * math.Sin(2*math.Pi*tremorHzX*h.t))),
		int(math.Round(amp * math.Sin(2*math.Pi*tremorHzY*h.t)))
}

// drawThird renders one instrument: ring, label and tag, the numbers pair, the
// measure, the tail. The ring and the temperature carry their heat; the rest of the
// pair reads in the third's own tint.
func (h *Header) drawThird(c render.Canvas, i int, tint render.Color) {
	th := h.Th
	ts := th.TypeScale
	t := h.thirdRect(i)
	third := &h.thirds[i]
	mix := h.mix[i].Value()
	pad := h.Pad()
	valCol := ink(th, tint)

	if i > 0 { // the hairline between instruments
		c.FillRect(render.Rect{X: t.X, Y: t.Y + pad, W: 1, H: t.H - 2*pad},
			render.Color{R: 255, G: 255, B: 255, A: 30})
	}

	// Ring gauge, its number inside at the detail tier, both in the load's heat (the
	// number in the heat's ink, so a cool ring's number still reads); past ninety the
	// ring and its number shake a little, the card chewing.
	d := t.H - 2*pad
	if d > t.W/3 {
		d = t.W / 3
	}
	frac := h.gauge[i].Value()
	jx, jy := h.tremor(frac)
	cx, cy := t.X+pad+d/2+jx, t.Y+t.H/2+jy
	heat := pane.ToneWith(th, pane.LoadRamp(th, tint).At(frac), mix)
	render.Ring(c, cx, cy, d/2, ts.Micro/3, frac, heat, render.Color{R: 255, G: 255, B: 255, A: 26})
	ra := h.Mono.Atlas(ts.Detail)
	ring := strconv.AppendInt(h.nbuf[:0], int64(math.Round(frac*100)), 10) // rolls with the arc
	c.DrawTextBytes(ra, ring, cx-ra.MeasureBytes(ring)/2, cy-ra.LineHeight/2, ink(th, heat))
	if frac >= tremorFrom {
		render.Ripple(c, cx, cy, d/2, math.Mod(h.t, ripplePeriod)/rippleDur, heat)
	}

	// The label row at the detail tier: the identity in the third's ink, and right of it
	// what the card has loaded in the theme's text, never reaching the label. Both are
	// read from across the room (operator 2026-11-25: the model was gray on black).
	x := t.X + pad + d + pad
	right := t.X + t.W - pad
	la := h.Sans.Atlas(ts.Detail)
	labelY := t.Y + pad/3
	render.DrawSpaced(c, la, third.Label, x, labelY, 3, pane.ToneWith(th, valCol, mix))
	if tagMax := right - (x + pane.SpacedWidth(la, third.Label, 3) + pad); third.tagN > 0 && tagMax > 0 {
		tag := third.Tag()
		w := min(la.MeasureBytes(tag), tagMax)
		render.DrawFitBytes(c, la, tag, right-w, labelY, w, pane.ToneWith(th, th.Text, mix))
	}

	// The numbers row: the measure right-aligned in the ladder's second face, taking up
	// to half the row, its unit beside it; the pair in the third face takes what is left.
	rowY := labelY + la.LineHeight
	ua := h.Sans.Atlas(ts.Micro)
	unitW := 0
	if third.unitN > 0 {
		unitW = ua.MeasureBytes(third.Unit()) + pad/2
	}
	vf := h.ValueFont()
	txt := third.Word()
	if _, ok := third.Measure(); ok {
		txt = strconv.AppendFloat(h.nbuf[:0], h.measure[i].Value(), 'f', 1, 64)
	}
	numMax := (right - x) / 2
	ma := pane.FitFace(vf, txt, ladderFace(vf, 1), numMax)
	numW := min(ma.MeasureBytes(txt), numMax)
	rateCol := pane.ToneWith(th, th.Active, max(mix, h.rateMix[i].Value()))
	switch {
	case third.holder: // a holder's name is read: the text, never the dim text
		rateCol = pane.ToneWith(th, th.Text, max(mix, h.rateMix[i].Value()))
	case third.wordN > 0: // an em dash: an absent fact, quiet
		rateCol = pane.ToneWith(th, th.TextDim, max(mix, h.rateMix[i].Value()))
	}
	rateCol = render.Lerp(rateCol, th.Hero, 0.7*h.flash[i])
	nx := right - unitW - numW
	if render.Flame().EpisodeAt(render.FlameRail)%len(h.thirds) == i {
		// The rail's flame: a cool lick under the measure, a different third each
		// episode, behind the glyphs.
		render.Flame().DrawLick(c, render.Rect{X: nx, Y: rowY, W: numW, H: ma.LineHeight}, render.D().Glow,
			th.Active, 0.9, render.FlameRail)
	}
	echo := (h.flash[i] - (1 - echoSpan)) / echoSpan
	if beat, on := h.numberGlitch(i); on {
		// The glitch: the measure splits into its chromatic echoes two pixels apart
		// and, through the middle of it, one of its glyphs cycles through scramble
		// glyphs.
		echo = 1
		if beat > 0.3 && beat < 0.8 && len(txt) > 0 {
			tick := int(h.t * pane.DecodeRate)
			g := append(h.gbuf[:0], txt...)
			if k := (tick + i) % len(g); g[k] != '.' {
				g[k] = byte(pane.ScrambleGlyph(k, tick))
			}
			txt = g
		}
	}
	if echo > 0 {
		left := th.Active
		left.A = uint8(120 * echo)
		right2 := th.Notable
		right2.A = uint8(120 * echo)
		render.DrawFitBytes(c, ma, txt, nx-2, rowY, numW, left)
		render.DrawFitBytes(c, ma, txt, nx+2, rowY, numW, right2)
	}
	render.DrawFitBytes(c, ma, txt, nx, rowY, numW, rateCol)
	if third.unitN > 0 {
		c.DrawTextBytes(ua, third.Unit(), right-unitW+pad/2, rowY+ma.Ascent-ua.Ascent, pane.ToneWith(th, valCol, mix))
	}
	pairMax := right - x - pad - unitW - numW
	pair := pane.FitFace(vf, third.Val(), ladderFace(vf, 2), pairMax)
	pairY := rowY + ma.Ascent - pair.Ascent
	if pairMax > 0 {
		h.drawPair(c, pair, third, x, pairY, pairMax, pane.ToneWith(th, valCol, mix),
			pane.ToneWith(th, h.tempRamp(i).At(third.temp), mix))
	}

	// The tail takes what is left under the row. The row is figures and capitals, which
	// stand on the baseline, so the tail starts under the baseline rather than under
	// the face's descender room: the detail-tier label row above costs it nothing.
	tailY := max(rowY+ma.Ascent, pairY+pair.Ascent) + pad/3
	tailH := t.Y + t.H - pad/4 - tailY
	if tailH > 4 {
		h.tails[i].DrawArea(c, render.Rect{X: x, Y: tailY, W: right - x, H: tailH},
			pane.ToneWith(th, tint, mix), render.D().Dot)
	}
}

// drawPair draws the numbers pair with the temperature in its heat color and the rest
// in the third's tint, segment after segment on one pen; a pair that cannot fit whole
// is fitted in the tint alone.
func (h *Header) drawPair(c render.Canvas, a *render.Atlas, third *headerThird, x, y, maxW int, col, heat render.Color) {
	val := third.Val()
	if a.MeasureBytes(val) > maxW || third.tempN == 0 {
		render.DrawFitBytes(c, a, val, x, y, maxW, col)
		return
	}
	end := third.tempAt + third.tempN
	x += c.DrawTextBytes(a, val[:third.tempAt], x, y, col)
	x += c.DrawTextBytes(a, val[third.tempAt:end], x, y, heat)
	c.DrawTextBytes(a, val[end:], x, y, col)
}

func findCard(view state.View, id string) (state.GPUCard, bool) {
	for _, cd := range view.GPU.Cards {
		if cd.ID == id {
			return cd, true
		}
	}
	return state.GPUCard{ID: id}, false
}

func findHost(view state.View, id string) (state.HostCard, bool) {
	for _, hc := range view.Hosts.Cards {
		if hc.ID == id {
			return hc, true
		}
	}
	return state.HostCard{ID: id}, false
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

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
