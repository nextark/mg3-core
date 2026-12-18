// Package backends is the LOADED strip: one cell per serving backend, the cells named
// by the layout (options.rows, "card-a,card-b,card-c,slot-a"), in the operator's row form
// `card-a model-a 48.0 T/S · 6.9/32G`, laid in two columns when the pane is too short
// for one under the other (operator, M12: "a small list of which one is loaded"). The
// loaded model is the cell's hero, else whatever occupies the card; lease holder,
// tok/s and VRAM support it. A render job flips the hierarchy (operator 2026-12-10):
// the runner (WORKER) is the hero in white and the model it runs (RENDER-MODEL-2, RENDER-MODEL,
// RENDER-MODEL-3) stands in the support where the holder's name used to sit. A backend the
// layout expects and the gateway does not report is a designed NOT REPORTED cell: its
// absence is the fact worth showing.
package backends

import (
	"strconv"
	"strings"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// row is one pre-composed segment line (built when the snapshot changes, so the
// draw path stays allocation-free).
type row struct {
	label   string  // display label
	hero    []byte  // what is loaded or occupying the backend
	support []byte  // holder, tok/s, VRAM
	short   []byte  // the same without the VRAM text, which the ring carries anyway
	least   []byte  // the holder alone: the rate is on the rail too
	hasData bool    // false: the designed absent treatment
	vram    float64 // the share of the card's memory in use; below zero without a reading
}

// List renders the backends segments.
type List struct {
	pane.Base
	ids   []string // expected rows, in order (empty: whatever is reported)
	rows  []row
	seen  *state.Snapshot
	stale state.DomainStatus
}

// NewList builds the pane. rows is the layout's comma-separated row ids.
func NewList(id string, sans, mono *render.Font, rows string) *List {
	_ = id
	l := &List{Base: pane.NewBase(sans, mono)}
	for _, r := range strings.Split(rows, ",") {
		if r = strings.TrimSpace(r); r != "" {
			l.ids = append(l.ids, r)
		}
	}
	return l
}

// ID implements pane.Pane.
func (l *List) ID() string { return "backends" }

// Layout implements pane.Pane.
func (l *List) Layout(r render.Rect, th config.Theme) { l.Base.Layout(r, th) }

// Update implements pane.Pane.
func (l *List) Update(dt float64, view state.View) {
	l.stale = view.Status(view.Now, state.DomainHosts)
	l.Base.Advance(dt, l.stale.Level != state.LevelFresh)
	if view.Snapshot == l.seen {
		return
	}
	l.seen = view.Snapshot
	l.rows = l.rows[:0]
	if len(l.ids) > 0 {
		for _, id := range l.ids {
			l.rows = append(l.rows, composeRow(id, view))
		}
		return
	}
	for _, h := range view.Hosts.Cards {
		l.rows = append(l.rows, composeRow(h.ID, view))
	}
}

// composeRow joins one backend's gateway facts and GPU telemetry.
func composeRow(id string, view state.View) row {
	r := row{label: strings.ToUpper(id)}
	var host state.HostCard
	reported := false
	for _, h := range view.Hosts.Cards {
		if h.ID == id {
			host, reported = h, true
		}
	}
	var gpu state.GPUCard
	isGPU := false
	for _, g := range view.GPU.Cards {
		if g.ID == id {
			gpu, isGPU = g, true
		}
	}
	r.vram = -1
	if gpu.MemTotal > 0 {
		r.vram = float64(gpu.MemUsed) / float64(gpu.MemTotal)
	}
	if !reported && !isGPU {
		r.hero = []byte("NOT REPORTED")
		return r
	}
	r.hasData = true
	hero := host.Model
	if host.Render && host.Holder != "" {
		// A render job speaks for its executor: the runner (WORKER) leads the
		// cell in white and the model it runs (RENDER-MODEL-2, RENDER-MODEL, RENDER-MODEL-3) moves to
		// the support line, where the holder's name used to sit (operator
		// 2026-12-10: "worker on top, the model where tok/s is").
		hero = host.Holder
	}
	if hero == "" {
		hero = gpu.Occupant
	}
	if hero == "" {
		hero = pane.EmDash()
	}
	r.hero = []byte(hero)
	r.support = supportLine(host, gpu, true, true)
	r.short = supportLine(host, gpu, true, false)
	r.least = supportLine(host, gpu, false, false)
	return r
}

// supportLine renders "CODER P1 · 48.0 T/S · 6.9/32G", each part only when true; the
// rate and the VRAM text only when asked, since the rail and the row's ring carry them.
// On a render row the first part is the render model (the executor is the hero), and
// the rate carries the job's own unit (IT/S, S/IT) instead of T/S.
func supportLine(h state.HostCard, g state.GPUCard, rate, vram bool) []byte {
	const gib = 1024 * 1024 * 1024
	buf := make([]byte, 0, 48)
	sep := func() {
		if len(buf) > 0 {
			buf = append(buf, ' ', 0xC2, 0xB7, ' ')
		}
	}
	name := h.Holder
	if h.Render && h.Model != "" {
		name = h.Model // the runner is the hero; the model names the work
	}
	if name != "" {
		buf = append(buf, strings.ToUpper(name)...)
		if h.Priority > 0 {
			buf = append(buf, ' ', 'P')
			buf = strconv.AppendInt(buf, int64(h.Priority), 10)
		}
		if h.Phase == "parked" {
			buf = append(buf, " PARKED "...)
			buf = pane.AppendAge(buf, h.IdleS)
		}
	}
	if rate && h.HasPace {
		sep()
		buf = strconv.AppendFloat(buf, h.TokPerSec, 'f', 1, 64)
		if h.Render && h.RateUnit != "" {
			buf = append(buf, ' ')
			buf = append(buf, strings.ToUpper(h.RateUnit)...) // it/s or s/it, not tokens
		} else {
			buf = append(buf, " T/S"...)
		}
	}
	if vram && g.MemTotal > 0 {
		sep()
		buf = strconv.AppendFloat(buf, float64(g.MemUsed)/gib, 'f', 1, 64)
		buf = append(buf, '/')
		buf = strconv.AppendFloat(buf, float64(g.MemTotal)/gib, 'f', 0, 64)
		buf = append(buf, 'G')
	}
	return buf
}

// Draw implements pane.Pane. One cell per backend: a ring of the card's memory in
// use, the id, the hero, its support pinned right. The cells run one under the other
// when they fit, else in two columns. Widths are measured, so nothing overprints; a
// support line that does not fit beside the hero drops its VRAM text, then its rate,
// before it is ever cut mid-number.
func (l *List) Draw(c render.Canvas) {
	r := l.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := l.Th
	ts := th.TypeScale
	l.DrawGlass(c, th.Active, false)
	pad := l.Pad()
	top := l.Title(c, r, "LOADED")
	l.StaleTag(c, r, l.stale)

	hero := l.Mono.Atlas(ts.Detail)
	micro := l.Mono.Atlas(ts.Micro)
	ringD := hero.LineHeight * 4 / 5 // the memory ring sits inside the row
	idW := 0
	for i := range l.rows {
		if w := micro.MeasureString(l.rows[i].label); w > idW {
			idW = w
		}
	}
	n := len(l.rows)
	avail := r.Y + r.H - pad/2 - top
	cols := 1
	if n > 0 && avail/n < hero.LineHeight {
		cols = 2
	}
	perCol := (n + cols - 1) / cols
	pitch := hero.LineHeight
	if perCol > 0 {
		if p := avail / perCol; p > pitch {
			pitch = p
		}
	}
	cellW := (r.W - 2*pad - (cols-1)*pad) / cols
	for i := range l.rows {
		x := r.X + pad + (i/perCol)*(cellW+pad)
		right := x + cellW
		idX := x + ringD + pad/2
		y := top + (i%perCol)*pitch
		if y+hero.LineHeight > r.Y+r.H {
			break
		}
		rw := &l.rows[i]
		heroCol, supCol := l.Tone(th.Text), l.Tone(th.TextDim)
		if !rw.hasData {
			heroCol = l.Tone(th.Stale)
		}
		baseline := y + hero.Ascent - micro.Ascent
		// The memory ring: lit by the share in use, neutral at any level (a resident
		// model fills its card by design); a backend without a reading carries the
		// empty track.
		track := l.Tone(render.Color{R: 255, G: 255, B: 255, A: 26})
		fill := l.Tone(th.Text)
		frac := rw.vram
		if frac < 0 {
			frac = 0
		}
		render.Ring(c, x+ringD/2, y+hero.LineHeight/2, ringD/2, ringD/6, frac, fill, track)
		c.DrawText(micro, rw.label, idX, baseline, l.Tone(th.TextDim))
		heroX := idX + idW + pad/2
		heroMax := right - heroX
		// What is loaded stays readable; the support gives up its VRAM text, then
		// its rate, before it ellipsizes.
		sup := rw.support
		supMax := heroMax - pad/2 - hero.MeasureBytes(rw.hero)
		for _, shorter := range [2][]byte{rw.short, rw.least} {
			if micro.MeasureBytes(sup) > supMax {
				sup = shorter
			}
		}
		if supW := micro.MeasureBytes(sup); supW > 0 && supW <= supMax {
			render.DrawFitBytes(c, micro, sup, right-supW, baseline, supW, supCol)
			heroMax = right - supW - pad/2 - heroX
		}
		face := pane.FitFace(l.Mono, rw.hero, ts.Detail, heroMax)
		render.DrawFitBytes(c, face, rw.hero, heroX, y+hero.Ascent-face.Ascent, heroMax, heroCol)
	}
}
