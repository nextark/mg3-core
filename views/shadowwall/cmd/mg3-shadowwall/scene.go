package main

import (
	"fmt"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/backends"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/chrome"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/cmdcore"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/desk"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/field"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/recent"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/roster"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/web"
)

// scene is the compositor's pane set: the DESIGN §0 atmosphere layer,
// persistent chrome, and the wall's one page (a set of scene panes).
type scene struct {
	all       []pane.Pane
	chrome    []pane.Pane
	page      []pane.Pane
	pageID    string
	atmo      *render.Atmosphere
	snowFront render.SnowFront // the season up front: near flakes crossing the room in front of the panes
	snowTint  render.Color     // the near snow's tint: the room's own cool light
	age       float64          // seconds the scene has run (the reveal's clock)
	live      bool             // Advance has run: the reveal applies
	// The night light (DESIGN §3): the frame is multiplied by nightTint as far as night
	// says, in [0,1], set each frame from the theme's schedule (never in mock or review).
	night     float64
	nightTint render.Color
}

// nightTint is the night light's white point as a frame multiplier: white (no shift)
// for a wall without one.
func nightTint(n config.Night) render.Color {
	if !n.Enabled {
		return render.Color{R: 255, G: 255, B: 255, A: 255}
	}
	return render.Kelvin(n.Kelvin)
}

// The reveal: at start each pane rises revealRise px and fades in over revealDur
// seconds, each revealStagger seconds after the one before it, in draw order.
const (
	revealRise    = 28
	revealDur     = 0.7
	revealStagger = 0.07
)

// Advance moves the scene's clock by one frame.
func (sc *scene) Advance(dt float64) {
	sc.age += dt
	sc.live = true
	sc.snowFront.Update(dt)
}

// reveal is the i-th pane's rise and alpha at this instant: settled once its reveal
// has run, and always settled for a scene nobody advances (a still frame).
func (sc *scene) reveal(i int) (int, float64) {
	if !sc.live {
		return 0, 1
	}
	t := (sc.age - float64(i)*revealStagger) / revealDur
	if t >= 1 {
		return 0, 1
	}
	if t <= 0 {
		return revealRise, 0
	}
	e := render.EaseOutCubic(t)
	return int((1 - e) * revealRise), e
}

// buildScene instantiates and lays out every pane in the layout. Unknown
// kinds are a config concern (validated earlier); a miss here is a wiring
// bug.
func buildScene(cfg config.Config, sans, mono, display, value *render.Font, backendLabel string, mock bool) (*scene, error) {
	lo := cfg.Layout
	sc := &scene{nightTint: nightTint(cfg.Theme.Night)}
	if lo.Atmosphere {
		top := render.Lerp(cfg.Theme.Background, cfg.Theme.Surface, 0.22)
		sc.atmo = render.NewAtmosphere(lo.CanvasW, lo.CanvasH, top, cfg.Theme.Background)
		sc.atmo.Light(render.Lights{Cool: cfg.Theme.Cool, Flame: cfg.Theme.Active})
		sc.atmo.Dark = backendLabel == "SOFTWARE"
	}
	// The near snow is the room's season up front: the same cool light the
	// far layer carries, drawn in front of the glass.
	sc.snowTint = cfg.Theme.Cool
	byID := make(map[string]pane.Pane, len(lo.Panes))
	for _, spec := range lo.Panes {
		p, err := buildPane(spec, sans, mono, backendLabel, mock, sc)
		if err != nil {
			return nil, err
		}
		p.Layout(lo.RectPx(spec.Rect), cfg.Theme)
		if sd, ok := p.(interface{ SetDisplay(*render.Font) }); ok {
			sd.SetDisplay(display)
		}
		if sv, ok := p.(interface{ SetValue(*render.Font) }); ok {
			sv.SetValue(value)
		}
		byID[spec.ID] = p
		sc.all = append(sc.all, p)
	}
	for _, id := range lo.Chrome {
		p, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("scene: chrome pane %q not built", id)
		}
		sc.chrome = append(sc.chrome, p)
	}
	// The layout owns the page count (config.Load refuses anything but one).
	pg := lo.Pages[0]
	for i, id := range pg.Panes {
		p, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("scene: page %q pane %q not built", pg.ID, id)
		}
		// The season's ornaments: each card of the page wears a different one,
		// assigned by its place in the page (the scene's bookkeeping of who sits
		// on the wall) — not a hash of the rect, which cannot be made
		// collision-free on this layout. Off-page panes (chrome) stay -1.
		if so, ok := p.(interface{ SetOrnamentSlot(int) }); ok {
			so.SetOrnamentSlot(i)
		}
		sc.page = append(sc.page, p)
	}
	sc.pageID = pg.ID
	return sc, nil
}

func buildPane(spec config.PaneSpec, sans, mono *render.Font, backendLabel string, mock bool, sc *scene) (pane.Pane, error) {
	switch spec.Kind {
	case "chrome.header":
		return chrome.NewHeader(spec.ID, sans, mono,
			spec.Options["card_a"], spec.Options["card_b"]), nil
	case "chrome.alerts":
		return chrome.NewAlertBand(spec.ID, sans, mono), nil
	case "chrome.feed":
		return chrome.NewEventFeed(spec.ID, sans, mono), nil
	case "command.hero":
		return cmdcore.NewCore(spec.ID, sans, mono), nil
	case "roster.roster":
		return roster.NewRoster(spec.ID, sans, mono), nil
	case "desk.console":
		return desk.NewConsole(spec.ID, sans, mono), nil
	case "field.console":
		return field.NewConsole(spec.ID, sans, mono), nil
	case "recent.list":
		l := recent.NewList(spec.ID, sans, mono)
		// A dedicated source card (the wall's PAYMENTS card): options.view
		// pins it instead of cycling through the sources.
		if v, ok := spec.Options["view"]; ok && v != "" {
			l.SetView(v)
		}
		return l, nil
	case "backends.list":
		return backends.NewList(spec.ID, sans, mono, spec.Options["rows"]), nil
	case "web.sites":
		return web.NewSites(spec.ID, sans, mono), nil
	}
	return nil, fmt.Errorf("scene: unknown pane kind %q", spec.Kind)
}

// onWall reports whether a pane draws on the wall: chrome, or on its page.
func onWall(lo config.Layout, paneID string) bool {
	for _, id := range lo.Chrome {
		if id == paneID {
			return true
		}
	}
	for _, id := range lo.Pages[0].Panes {
		if id == paneID {
			return true
		}
	}
	return false
}

// draw composites one frame: atmosphere ground first (it IS the frame's
// background), then the page, chrome last so it stays persistent and quiet.
func (sc *scene) draw(c render.Canvas, lo config.Layout) {
	if sc.atmo != nil {
		sc.atmo.Draw(c)
		// The room's one moving light: every pane catches it as it passes.
		x, w, on := sc.atmo.LightX()
		for _, p := range sc.all {
			if l, ok := p.(interface{ RoomLight(x, w float64, on bool) }); ok {
				l.RoomLight(x, w, on)
			}
		}
	}
	for i, p := range sc.page {
		dy, a := sc.reveal(len(sc.chrome) + i) // the chrome arrives first
		c.Push(0, dy, a)                       // per-pane scope: Clip() must not leak
		p.Draw(c)
		c.Pop()
	}
	for i, p := range sc.chrome {
		dy, a := sc.reveal(i)
		c.Push(0, dy, a)
		p.Draw(c)
		c.Pop()
	}
	if sc.night > 0 {
		// The night light: the whole frame, room and panes alike, multiplied by the
		// night's white point, as far into the night as the schedule says.
		c.Multiply(render.Rect{X: 0, Y: 0, W: lo.CanvasW, H: lo.CanvasH},
			render.Lerp(render.Color{R: 255, G: 255, B: 255, A: 255}, sc.nightTint, sc.night))
	}
	// The season up front (operator 2026-12-11: "you could put the snow up
	// front"): the near layer crosses the room AFTER the panes and before the
	// night light — snow is the room's, the night takes it with the room.
	// The flakes are crisp crystals (D().Flake) with a faint halo of the
	// room's own light, drawn in the decor kit built once at init.
	sc.snowFront.Draw(c, render.Rect{X: 0, Y: 0, W: lo.CanvasW, H: lo.CanvasH}, render.D(), sc.snowTint, 1)
}
