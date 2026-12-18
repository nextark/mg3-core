// Package field is the Field console (PLAN.md panes): a hero pill over the
// VM, capture, tunnel and web UI states, an em dash where the producer is silent.
package field

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Console renders the Field state console.
type Console struct {
	pane.Base
	id    string
	m     state.Field
	stale state.DomainStatus
}

// NewConsole builds the Field console.
func NewConsole(id string, sans, mono *render.Font) *Console {
	return &Console{id: id, Base: pane.NewBase(sans, mono)}
}

// ID implements pane.Pane.
func (c *Console) ID() string { return c.id }

// Layout implements pane.Pane.
func (c *Console) Layout(r render.Rect, th config.Theme) { c.Base.Layout(r, th) }

// Update implements pane.Pane.
func (c *Console) Update(dt float64, view state.View) {
	c.stale = view.Status(view.Now, state.DomainField)
	c.Base.Advance(dt, c.stale.Level != state.LevelFresh)
	c.m = view.Field
}

func heroText(h state.FieldHero) (string, state.Severity) {
	switch h {
	case state.FieldPhoneCaptureActive:
		return "CAPTURING", state.SeverityInfo
	case state.FieldPhoneLabActive:
		return "PHONE LAB", state.SeverityInfo
	case state.FieldNeedsAttention:
		return "ATTENTION", state.SeverityBad
	}
	return "IDLE", state.SeverityWarn
}

// Draw implements pane.Pane.
func (c *Console) Draw(cnv render.Canvas) {
	r := c.R
	if r.Empty() {
		return
	}
	cnv.Clip(r)
	th := c.Th
	word, sev := heroText(c.m.Hero)
	col := th.Active
	switch sev {
	case state.SeverityWarn:
		col = th.TextDim
	case state.SeverityBad:
		col = th.Crit
	}
	c.DrawGlass(cnv, col, sev == state.SeverityBad)
	pad := c.Pad()
	x := r.X + pad
	right := r.X + r.W - pad
	y := c.Title(cnv, r, "Field")
	if !c.StaleTag(cnv, r, c.stale) {
		title := c.Sans.Atlas(th.TypeScale.Title)
		c.Pill(cnv, right, r.Y+pad/2, r.W-2*pad-pane.SpacedWidth(title, "Field", 3)-pad,
			append(c.Buf[:0], word...), col, sev == state.SeverityInfo)
	}
	valX := r.X + r.W*48/100
	for _, kv := range [...]struct{ k, v string }{
		{"VM", c.m.VM}, {"CAPTURE", c.m.Capture}, {"TUNNEL", c.m.Tunnel}, {"WEB UI", c.m.WebUI},
	} {
		// The value bytes are appended past the pill's: KV reads them before the
		// next row reuses the scratch.
		y = c.KV(cnv, x, valX, right, y, kv.k, append(c.Buf[:0], kv.v...), c.Tone(th.Text))
	}
}
