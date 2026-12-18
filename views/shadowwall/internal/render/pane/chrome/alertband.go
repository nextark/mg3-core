package chrome

import (
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// alertRotateS is how long one alert holds before the next (calm: well under the
// ambient-loop rate); alertSlideS is the slide between them.
const (
	alertRotateS = 5.0
	alertSlideS  = 0.45
)

// eventSecs is the scan-sweep envelope after an alert arrives.
const eventSecs = 2.5

// alertSources are what the pane speaks for: the merged list and the probes behind
// it. The merged list is stamped by whichever source published last, so its own
// freshness cannot show one of them has stopped.
var alertSources = [...]state.Domain{state.DomainAlerts, state.DomainIncidents, state.DomainInquiries, state.DomainWatch}

// AlertBand is the wall's overall state, always on screen so the answer to "is
// anything wrong" is in the same place: a calm ALL CLEAR, or the count and one
// alert at a time, rotating, worst first. It holds its own slot because alerts can
// stand for days (a failed job waits for a person), and an overlay would hide
// whatever it covered for as long. ALL CLEAR is a claim about current readings, so
// with a stale source the quiet pane says it has not checked.
type AlertBand struct {
	pane.Base
	id        string
	items     []state.Alert // the alerts the band speaks: the worst severity standing (topSeverity)
	top       []state.Alert // items' backing store, reused every frame
	anomalies int
	stale     state.DomainStatus // the worst of alertSources
	tag       [24]byte
	next      [96]byte // the headline sliding in, formatted on the draw path
	rot       float64
	eventT    float64
	sig       string
	sigN      int
	breath    render.Pulse
}

// NewAlertBand builds the alert pane.
func NewAlertBand(id string, sans, mono *render.Font) *AlertBand {
	return &AlertBand{id: id, Base: pane.NewChrome(sans, mono), eventT: eventSecs,
		breath: render.NewPulse(render.MaxPulseHz / 2)}
}

// ID implements pane.Pane.
func (a *AlertBand) ID() string { return a.id }

// Layout implements pane.Pane.
func (a *AlertBand) Layout(r render.Rect, th config.Theme) { a.Base.Layout(r, th) }

// Update implements pane.Pane (dt-based rotation + arrival envelope).
func (a *AlertBand) Update(dt float64, view state.View) {
	a.Base.Advance(dt, false)
	a.breath.Update(dt)
	a.top = topSeverity(a.top[:0], view.Alerts.Items)
	a.items = a.top
	a.anomalies = view.Alerts.Anomalies
	a.stale = worstSource(view)
	a.rot += dt
	a.eventT += dt
	if len(a.items) == 0 {
		a.sig, a.sigN = "", 0
		return
	}
	if head := a.items[0].Headline; head != a.sig || len(a.items) != a.sigN {
		a.sig, a.sigN, a.eventT = head, len(a.items), 0
	}
}

// severityRank orders the severities the band weighs (bad above warn above the rest).
func severityRank(s state.Severity) int {
	switch s {
	case state.SeverityBad:
		return 2
	case state.SeverityWarn:
		return 1
	}
	return 0
}

// topSeverity appends to dst the alerts of the worst severity standing, in their given
// order. The band rotates among those only: a critical is never rotated away behind
// warnings (2026-11-17: an open honey read spoke one turn in seven, in the color of the
// warnings around it). The count beside the line still names every alert.
func topSeverity(dst, items []state.Alert) []state.Alert {
	best := -1
	for i := range items {
		if r := severityRank(items[i].Severity); r > best {
			best = r
		}
	}
	for i := range items {
		if severityRank(items[i].Severity) == best {
			dst = append(dst, items[i])
		}
	}
	return dst
}

// worstSource resolves the staleness of everything the pane speaks for.
func worstSource(view state.View) state.DomainStatus {
	worst := view.Status(view.Now, alertSources[0])
	for _, d := range alertSources[1:] {
		st := view.Status(view.Now, d)
		if st.Level > worst.Level || (st.Level == worst.Level && st.Age > worst.Age) {
			worst = st
		}
	}
	return worst
}

// drawStaleTag right-aligns the undimmed stale label on a line and returns the width
// left of it. A fresh pane has no tag and keeps the whole line.
func (a *AlertBand) drawStaleTag(c render.Canvas, right, y, w int) int {
	if a.stale.Level == state.LevelFresh {
		return w
	}
	la := a.Mono.Atlas(a.Th.TypeScale.Micro)
	tag := pane.StaleText(a.tag[:0], a.stale)
	tw := la.MeasureBytes(tag)
	c.DrawTextBytes(la, tag, right-tw, y, a.LabelColor())
	return w - tw - a.Pad()
}

// Draw implements pane.Pane.
func (a *AlertBand) Draw(c render.Canvas) {
	r := a.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := a.Th
	ts := th.TypeScale
	pad := a.Pad()
	if len(a.items) == 0 {
		a.DrawGlass(c, th.OK, false)
		la := a.Sans.Atlas(ts.Detail)
		y := r.Y + (r.H-la.LineHeight)/2
		size := ts.Micro / 2
		x := r.X + pad + size + pad/2
		if a.stale.Level != state.LevelFresh {
			w := a.drawStaleTag(c, r.X+r.W-pad, y+la.Ascent-a.Mono.Atlas(ts.Micro).Ascent, r.X+r.W-pad-x)
			render.DrawFit(c, la, "ALERTS NOT CHECKED", x, y, w, th.TextDim)
			return
		}
		render.LED(c, r.X+pad, y+(la.LineHeight-size)/2, size, th.OK, a.breath.Value(), render.D().Core)
		c.DrawText(la, "ALL CLEAR", x, y, th.TextDim)
		return
	}

	accent := th.Warn
	for i := range a.items {
		if a.items[i].Severity == state.SeverityBad {
			accent = th.Crit
		}
	}
	a.DrawGlass(c, accent, true)
	tint := accent
	tint.A = 14
	render.FillRoundRect(c, r, 20, tint)

	it := &a.items[int(a.rot/alertRotateS)%len(a.items)]
	head := append(a.Buf[:0], it.Headline...)
	w := r.W - 2*pad
	ha := pane.FitFace(a.Sans, head, ts.Strip, w)
	la := a.Sans.Atlas(ts.Micro)
	y := r.Y + (r.H-ha.LineHeight-la.LineHeight)/2
	// The alert that speaks gives way to the next in two beats at the end of its hold,
	// fading out and then the next fading in, never two lines at once and never a
	// line cut (operator: one line that scrolls was enough).
	into := a.rot/alertRotateS - float64(int(a.rot/alertRotateS))
	beat := 0.0
	if len(a.items) > 1 && into > 1-alertSlideS/alertRotateS {
		beat = (into - (1 - alertSlideS/alertRotateS)) / (alertSlideS / alertRotateS)
	}
	if accent == th.Crit {
		render.Flame().DrawLick(c, render.Rect{X: r.X + pad, Y: y, W: w, H: ha.LineHeight}, render.D().Glow, th.Crit, 0.9, render.FlameNews)
	}
	switch {
	case beat < 0.5:
		c.Push(0, 0, 1-render.EaseInOutCubic(beat*2))
		c.DrawTextBytes(ha, fitted(ha, head, w), r.X+pad, y, accent)
		c.Pop()
	default:
		next := append(a.next[:0], a.items[(int(a.rot/alertRotateS)+1)%len(a.items)].Headline...)
		c.Push(0, 0, render.EaseOutCubic((beat-0.5)*2))
		c.DrawTextBytes(ha, fitted(ha, next, w), r.X+pad, y, accent)
		c.Pop()
	}
	if t := a.eventT / eventSecs; t < 1 {
		render.ScanSweep(c, render.Rect{X: r.X, Y: y, W: r.W, H: ha.LineHeight},
			render.EaseOutCubic(t), accent, render.D().Band)
	}
	// The second line: the evidence, with the count of alerts standing (and the stale
	// tag) pinned right, in the quiet color.
	line := a.drawStaleTag(c, r.X+pad+w, y+ha.LineHeight, w)
	if a.anomalies > 1 {
		cnt := strconv.AppendInt(a.next[:0], int64(a.anomalies), 10)
		cnt = append(cnt, " ALERTS"...)
		cw := la.MeasureBytes(cnt)
		c.DrawTextBytes(la, cnt, r.X+pad+line-cw, y+ha.LineHeight, th.TextDim)
		line -= cw + pad
	}
	if len(it.Evidence) > 0 {
		render.DrawFit(c, la, it.Evidence[0], r.X+pad, y+ha.LineHeight, line, th.Text)
	}
	// The season's trim: the alert band carries the light string of the
	// room, but no ornament — it is a status surface (a report), not a card
	// to dress (the operator: decoration must not cover the reading).
	a.DrawCardString(c, r)
}

// fitted returns head when it fits its face; a headline that cannot fit even the
// smallest face is cut to width rather than clipped mid-glyph.
func fitted(a *render.Atlas, head []byte, w int) []byte {
	for a.MeasureBytes(head) > w && len(head) > 0 {
		head = head[:len(head)-1]
	}
	return head
}
