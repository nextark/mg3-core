// Package roster is the SESSIONS pane: the coder sessions ROSTER is running, most urgent
// first, one row each: a status dot and workspace · what the session is about, a long
// one broken onto a second line rather than cut. It draws what fits whole and counts
// the rest. A fresh empty roster is a designed state; only missing data dims the pane.
package roster

import (
	"math"
	"strconv"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Roster renders the session rows.
type Roster struct {
	pane.Base
	id       string
	sessions []state.RosterSession // read-only reference into the snapshot
	stale    state.DomainStatus
	seen     *state.Snapshot
	rows     []rosterRow // composed when the snapshot changes; Draw never allocates
}

// rosterRow is one composed row: its lines and how many.
type rosterRow struct {
	lines [2]string
	n     int
}

// NewRoster builds the roster pane.
func NewRoster(id string, sans, mono *render.Font) *Roster {
	return &Roster{id: id, Base: pane.NewBase(sans, mono)}
}

// ID implements pane.Pane.
func (r *Roster) ID() string { return r.id }

// Layout implements pane.Pane.
func (r *Roster) Layout(rect render.Rect, th config.Theme) { r.Base.Layout(rect, th) }

// Update implements pane.Pane.
func (r *Roster) Update(dt float64, view state.View) {
	r.stale = view.Status(view.Now, state.DomainRoster)
	r.Base.Advance(dt, r.stale.Level != state.LevelFresh)
	r.sessions = view.ROSTER.Sessions
	if view.Snapshot != r.seen || len(r.rows) != len(r.sessions) {
		r.seen = view.Snapshot
		r.compose()
	}
}

// compose breaks each session's line for the pane's width once per snapshot.
func (r *Roster) compose() {
	r.rows = r.rows[:0]
	if r.R.Empty() || r.Sans == nil {
		return
	}
	atlas := r.Sans.Atlas(r.Th.TypeScale.Detail)
	pad := r.Pad()
	textW := r.R.W - 2*pad - r.Th.TypeScale.Micro/2 - pad/2
	for _, s := range r.sessions {
		line := s.Agent
		if s.Workspace != "" {
			line = s.Workspace
		}
		if s.Session != "" {
			line += " · " + s.Session
		}
		row := rosterRow{n: 1}
		row.lines[0], row.lines[1] = pane.BreakLine(atlas, line, textW)
		if row.lines[1] != "" {
			row.n = 2
		}
		r.rows = append(r.rows, row)
	}
}

// Draw implements pane.Pane.
func (r *Roster) Draw(c render.Canvas) {
	rect := r.R
	if rect.Empty() {
		return
	}
	c.Clip(rect)
	th := r.Th
	ts := th.TypeScale
	r.DrawGlass(c, th.Active, false)
	glow := render.D().Core
	gs := r.GlowScale()

	pad := r.Pad()
	x := rect.X + pad
	right := rect.X + rect.W - pad
	y := r.Title(c, rect, "SESSIONS")

	atlas := r.Sans.Atlas(ts.Detail)
	if len(r.sessions) == 0 {
		r.StaleTag(c, rect, r.stale)
		c.DrawText(atlas, "NO SESSIONS", x, y, r.Tone(th.TextDim))
		return
	}
	// The rows that fit whole, at an even gap up to half a line so a short roster
	// breathes; the rest are counted on the title row.
	gap := pad / 4
	avail := rect.Y + rect.H - pad/2 - y
	shown, used := 0, 0
	for shown < len(r.rows) {
		h := r.rows[shown].n*atlas.LineHeight + gap
		if used+h > avail {
			break
		}
		used += h
		shown++
	}
	if shown > 0 && shown == len(r.rows) {
		gap = min(gap+(avail-used)/shown, atlas.LineHeight/2)
	}
	if !r.StaleTag(c, rect, r.stale) {
		fact := strconv.AppendInt(r.Buf[:0], int64(shown), 10)
		if shown < len(r.sessions) {
			fact = strconv.AppendInt(append(fact, " OF "...), int64(len(r.sessions)), 10)
		}
		r.TitleFact(c, rect, fact, r.Tone(th.TextDim))
	}

	dotD := ts.Micro / 2
	textX := x + dotD + pad/2
	for i := 0; i < shown; i++ {
		s := &r.sessions[i]
		dot, text, pulse := th.Hairline, th.TextDim, 0.0
		switch s.State {
		case state.SessionWorking:
			dot, text, pulse = th.Active, th.Text, 0.6+0.4*r.Breath()
		case state.SessionBlocked:
			dot, text, pulse = th.Crit, th.Crit, 0.9
		case state.SessionIdle, state.SessionDone:
			dot = th.TextDim
		}
		render.LED(c, x, y+(atlas.LineHeight-dotD)/2, dotD, r.Tone(dot), pulse*gs, pane.Halo(glow, pulse*gs))
		row := &r.rows[i]
		for l := 0; l < row.n; l++ {
			render.DrawFit(c, atlas, row.lines[l], textX, y+l*atlas.LineHeight, right-textX, r.Tone(text))
		}
		if s.State == state.SessionWorking {
			// The activity trace: a faint line under a working row with a brighter
			// segment running it every traceEvery seconds, each row on its own beat.
			ty := y + row.n*atlas.LineHeight - 2
			faint := r.Tone(th.Active)
			faint.A = 40
			c.FillRect(render.Rect{X: textX, Y: ty, W: right - textX, H: 1}, faint)
			if into := math.Mod(r.Clock()+float64(i)*0.9, traceEvery); into < traceRun {
				p := render.EaseInOutCubic(into / traceRun)
				w := (right - textX) / 6
				c.BlitSpriteAdd(render.D().Band, render.Rect{X: textX - w/2 + int(p*float64(right-textX)), Y: ty - 1, W: w, H: 3},
					0.5*gs, th.Active)
			}
		}
		y += row.n*atlas.LineHeight + gap
	}
}

// traceEvery is how often a working agent's trace runs, and traceRun how long the run
// takes (DESIGN §4: well under the ambient-loop rate).
const (
	traceEvery = 6.0
	traceRun   = 2.4
)
