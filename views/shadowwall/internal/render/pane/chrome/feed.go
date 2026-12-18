package chrome

import (
	"strconv"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

const (
	feedArrive   = 0.35      // seconds a new row takes to slide in
	feedDecode   = 0.5       // seconds the new row's first line takes to resolve from a scramble
	feedScan     = 0.6       // seconds a band of light takes to cross the new row
	feedFlash    = 1.5       // seconds a new row glows in the accent before settling
	feedRest     = feedFlash // the longest beat: a feed born with its list plays none of them
	feedRowLines = 2         // a long event wraps once, then ellipsizes
)

// feedRow is one composed event row (built when the list changes; Draw only
// places bytes).
type feedRow struct {
	lines [feedRowLines]string
	n     int
	age   [8]byte
	ageN  int
	at    time.Time
	sev   state.Severity
}

// EventFeed is the wall's column of what just happened, newest first, each row with
// its relative age. The list comes from the event stream, so a quiet wall shows a
// quiet feed. The newest rows that fit whole are shown; a new one slides in at the top
// and pushes the rest down, and what no longer fits is counted at the foot. It never
// crawls: a crawl opened a hole under the title every cycle (M10).
type EventFeed struct {
	pane.Base
	id string

	seq     uint64
	rows    []feedRow
	arrive  float64 // seconds since the newest arrival
	ageT    float64
	now     time.Time
	started bool
	more    [12]byte // the foot's count, formatted when the rows change
	moreN   int
}

// NewEventFeed builds the feed column.
func NewEventFeed(id string, sans, mono *render.Font) *EventFeed {
	return &EventFeed{id: id, Base: pane.NewChrome(sans, mono), arrive: feedRest}
}

// ID implements pane.Pane.
func (f *EventFeed) ID() string { return f.id }

// Layout implements pane.Pane.
func (f *EventFeed) Layout(r render.Rect, th config.Theme) {
	f.Base.Layout(r, th)
	f.seq = 0 // the type scale may have changed: recompose
}

// Update implements pane.Pane.
func (f *EventFeed) Update(dt float64, view state.View) {
	f.Base.Advance(dt, false)
	f.now = view.Now
	if view.Events.Seq != f.seq || !f.started {
		if f.started && view.Events.Seq > f.seq && f.seq != 0 {
			f.arrive = 0
		}
		f.seq, f.started = view.Events.Seq, true
		f.compose(view.Events.Items)
		f.ageT = 0
	}
	f.arrive += dt
	f.ageT += dt
	if f.ageT >= 1 {
		f.ageT = 0
		f.refreshAges()
	}
}

func (f *EventFeed) textAtlas() *render.Atlas { return f.Sans.Atlas(f.Th.TypeScale.Micro) }
func (f *EventFeed) ageAtlas() *render.Atlas  { return f.Mono.Atlas(f.Th.TypeScale.Micro) }
func (f *EventFeed) pad() int                 { return f.Pad() }
func (f *EventFeed) rowGap() int              { return f.Th.TypeScale.Micro / 2 }

// ageWidth is the age column: wide enough for "59m" in its own face.
func (f *EventFeed) ageWidth() int { return f.ageAtlas().MeasureString("59m") + f.pad() }

// compose wraps each event into its row. It runs when the list changes, never per
// frame.
func (f *EventFeed) compose(items []state.Event) {
	f.rows = f.rows[:0]
	if f.R.Empty() {
		return
	}
	atlas := f.textAtlas()
	textW := f.R.W - 2*f.pad() - f.ageWidth()
	for _, ev := range items {
		text := ev.Text
		if ev.Count > 1 {
			text += " ×" + strconv.Itoa(ev.Count)
		}
		row := feedRow{at: ev.At, sev: ev.Severity, n: 1}
		row.lines[0], row.lines[1] = pane.BreakLine(atlas, text, textW)
		if row.lines[1] != "" {
			row.n = 2
		}
		f.rows = append(f.rows, row)
	}
	f.refreshAges()
}

func (f *EventFeed) refreshAges() {
	for i := range f.rows {
		r := &f.rows[i]
		age := f.now.Sub(r.at).Seconds()
		if age < 0 {
			age = 0
		}
		r.ageN = len(pane.AppendAge(r.age[:0], age))
	}
}

// rowColor settles from white to the row's severity as it ages in: an ordinary row in
// the quiet color (operator, M14: the events need not be bold), good news amber, a
// warning coral, a failure red (a flash from the accent would pass through green on
// its way to amber).
func (f *EventFeed) rowColor(r *feedRow) render.Color {
	th := f.Th
	base := th.TextDim
	switch r.sev {
	case state.SeverityNotable:
		base = th.Notable
	case state.SeverityWarn:
		base = th.Warn
	case state.SeverityBad:
		base = th.Crit
	}
	if flash := 1 - f.now.Sub(r.at).Seconds()/feedFlash; flash > 0 && r.sev != state.SeverityBad {
		return render.Lerp(base, th.Hero, flash)
	}
	return base
}

// Draw implements pane.Pane.
func (f *EventFeed) Draw(c render.Canvas) {
	r := f.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := f.Th
	f.DrawGlass(c, th.Active, false)
	bodyTop := f.Title(c, r, "EVENTS")
	bodyBot := r.Y + r.H - f.pad()

	atlas := f.textAtlas()
	if len(f.rows) == 0 {
		c.DrawText(atlas, "NOTHING YET", r.X+f.pad(), bodyTop, f.Tone(th.TextDim))
		return
	}
	// The rows that fit whole at rest; the rest are counted on the last line.
	shown, y := 0, bodyTop
	for i := range f.rows {
		h := f.rows[i].n*atlas.LineHeight + f.rowGap()
		if y+h > bodyBot {
			break
		}
		shown++
		y += h
	}
	micro := f.Sans.Atlas(th.TypeScale.Micro)
	if shown < len(f.rows) {
		// The foot's count takes the last line, at the cost of the last whole row if
		// that is the only room there is.
		for shown > 0 && y+micro.LineHeight > bodyBot {
			shown--
			y -= f.rows[shown].n*atlas.LineHeight + f.rowGap()
		}
		f.moreN = len(append(strconv.AppendInt(append(f.more[:0], '+'), int64(len(f.rows)-shown), 10), " EARLIER"...))
		render.DrawFitBytes(c, micro, f.more[:f.moreN], r.X+f.pad(), bodyBot-micro.LineHeight,
			r.W-2*f.pad(), f.Tone(th.TextDim))
		bodyBot -= micro.LineHeight + f.rowGap()
	}
	// The new head row slides in from above, pushing the rest down; a row pushed
	// across the foot fades as it goes.
	c.Push(0, 0, 1)
	c.Clip(render.Rect{X: r.X, Y: bodyTop, W: r.W, H: bodyBot - bodyTop})
	y = bodyTop
	if f.arrive < feedArrive {
		y -= int((1 - render.EaseOutCubic(f.arrive/feedArrive)) * float64(f.headH()))
	}
	f.drawRows(c, y, bodyTop, bodyBot, shown)
	c.Pop()
}

func (f *EventFeed) headH() int {
	return f.rows[0].n*f.textAtlas().LineHeight + f.rowGap()
}

// drawRows places the first shown rows from y, and during an arrival the one more
// that the slide is pushing out. A row crossing the foot fades by how far it is out.
func (f *EventFeed) drawRows(c render.Canvas, y, top, bot, shown int) {
	atlas, ageA := f.textAtlas(), f.ageAtlas()
	th := f.Th
	x := f.R.X + f.pad()
	textX := x + f.ageWidth()
	textW := f.R.X + f.R.W - f.pad() - textX
	n := shown
	if f.arrive < feedArrive && n < len(f.rows) {
		n++
	}
	for i := 0; i < n; i++ {
		row := &f.rows[i]
		h := row.n * atlas.LineHeight
		if y >= bot {
			break
		}
		alpha := 1.0
		if over := y + h - bot; over > 0 {
			alpha = 1 - float64(over)/float64(h)
		}
		c.Push(0, 0, alpha)
		if flash := 1 - f.now.Sub(row.at).Seconds()/feedFlash; i == 0 && flash > 0 {
			// The arrival tick: a bar of the accent beside the newest row,
			// gone as the row settles into its color.
			tick := th.Active
			tick.A = uint8(255 * flash)
			c.FillRect(render.Rect{X: f.R.X + f.pad()/3, Y: y + 2, W: 3, H: h - 4}, tick)
		}
		c.DrawTextBytes(ageA, row.age[:row.ageN], x, y+(atlas.Ascent-ageA.Ascent), f.Tone(th.TextDim))
		col := f.rowColor(row)
		for l := 0; l < row.n; l++ {
			if i == 0 && l == 0 && f.arrive < feedDecode && atlas.MeasureString(row.lines[0]) <= textW {
				pane.DrawDecode(c, atlas, textX, y, row.lines[0], f.arrive/feedDecode, col, f.Tone(th.TextDim))
				continue
			}
			render.DrawFit(c, atlas, row.lines[l], textX, y+l*atlas.LineHeight, textW, col)
		}
		if i == 0 && f.arrive < feedScan {
			// The scan: a band of the accent crosses the new row once, left to right.
			e := render.EaseOutCubic(f.arrive / feedScan)
			bw := textW / 3
			c.BlitSpriteAdd(render.D().Band, render.Rect{X: textX - bw/2 + int(e*float64(textW)), Y: y, W: bw, H: h},
				0.45*(1-e), th.Active)
		}
		c.Pop()
		y += h + f.rowGap()
	}
}
