package config

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// DESIGN.md section 2 size floors @1200p (hard: content moves up a tier or is
// dropped, never shrunk below its floor). FloorMicro is the operator's own: the
// smallest text they can read from across the room (2026-11-03).
const (
	floorHero   = 130
	floorStrip  = 40
	floorTitle  = 30
	floorDetail = 30
	FloorMicro  = 28
	floorValue  = 48
	maxTypePx   = 320
)

// DESIGN.md §4 motion ranges (number tween 300–600 ms; transition 400–700).
var (
	tweenRange      = [2]int{300, 600}
	fadeRange       = [2]int{100, 400}
	transitionRange = [2]int{400, 700}
	maxPulseHz      = 0.5
)

// backgroundVariants are the one-word ground palettes (round 6 theme
// variants): the whole wall ground flips by changing one word. Surface
// tints are low-chroma by design — the hue census exempts them (they
// classify grayscale).
var backgroundVariants = map[string]struct {
	bg, surf, hair, crit render.Color
	variant              string
}{
	"graphite": {
		bg: render.Color{R: 6, G: 8, B: 11, A: 255}, surf: render.Color{R: 17, G: 21, B: 28, A: 255},
		hair: render.Color{R: 38, G: 45, B: 56, A: 255}, crit: render.Color{R: 232, G: 86, B: 74, A: 255},
	},
	"oxblood": {
		// deep warm dark-red ground (low luminance) — round 10 ground
		// darkening: the content backdrop now sits at/below the footer
		// band's darkness so the faded cards read against depth. The
		// warmth stays; the value comes down.
		bg: render.Color{R: 15, G: 6, B: 6, A: 255}, surf: render.Color{R: 27, G: 12, B: 13, A: 255},
		hair: render.Color{R: 47, G: 26, B: 26, A: 255}, crit: render.Color{R: 224, G: 87, B: 74, A: 255},
	},
}

func validateTheme(tf themeFile) (Theme, error) {
	var th Theme

	// Background: explicit hex, or a one-word variant ("oxblood",
	// "graphite") that supplies the whole ground palette (round 6).
	bgv := strings.TrimSpace(tf.Background)
	switch {
	case strings.HasPrefix(bgv, "#"):
		c, err := render.ParseHex(bgv)
		if err != nil {
			return th, errf(CodeThemeColor, "theme.background", "%v", err)
		}
		th.Background = c
	case backgroundVariants[bgv].bg.A != 0:
		v := backgroundVariants[bgv]
		th.Variant = bgv
		th.Background, th.Surface, th.Hairline, th.Crit = v.bg, v.surf, v.hair, v.crit
	default:
		return th, errf(CodeThemeColor, "theme.background",
			"unknown variant %q (want #hex, graphite or oxblood)", bgv)
	}

	// Color roles: surface/hairline/crit come from the variant when one is
	// selected (their wire values are optional then); the rest required.
	colors := map[string]*render.Color{
		"hero":     &th.Hero,
		"ok":       &th.OK,
		"active":   &th.Active,
		"warn":     &th.Warn,
		"stale":    &th.Stale,
		"text":     &th.Text,
		"text_dim": &th.TextDim,
		"cool":     &th.Cool,
		"notable":  &th.Notable,
	}
	if th.Variant == "" {
		colors["surface"] = &th.Surface
		colors["hairline"] = &th.Hairline
		colors["crit"] = &th.Crit
	}
	wire := map[string]string{}
	for name, dst := range colors {
		raw := ""
		switch name {
		case "surface":
			raw = tf.Surface
		case "hairline":
			raw = tf.Hairline
		default:
			raw = tf.Colors[name]
		}
		if strings.TrimSpace(raw) == "" {
			return th, errf(CodeThemeColor, "theme."+name, "missing color value")
		}
		c, err := render.ParseHex(raw)
		if err != nil {
			return th, errf(CodeThemeColor, "theme."+name, "%v", err)
		}
		*dst = c
	}
	_ = wire

	ts := tf.TypeScale
	for _, step := range []struct {
		name  string
		got   int
		floor int
	}{
		{"type_scale.hero", ts.Hero, floorHero},
		{"type_scale.strip", ts.Strip, floorStrip},
		{"type_scale.title", ts.Title, floorTitle},
		{"type_scale.detail", ts.Detail, floorDetail},
		{"type_scale.micro", ts.Micro, FloorMicro},
		{"type_scale.value", ts.Value, floorValue},
	} {
		if step.got < step.floor || step.got > maxTypePx {
			return th, errf(CodeTypeFloor, "theme."+step.name,
				"%d px outside allowed range [%d, %d] (DESIGN.md tier floor)",
				step.got, step.floor, maxTypePx)
		}
	}
	th.TypeScale = TypeScale{Hero: ts.Hero, Strip: ts.Strip, Title: ts.Title, Detail: ts.Detail, Micro: ts.Micro, Value: ts.Value}
	th.Fonts = tf.Fonts

	for _, step := range []struct {
		name  string
		got   int
		limit [2]int
	}{
		{"motion.tween_ms", tf.Motion.TweenMs, tweenRange},
		{"motion.fade_ms", tf.Motion.FadeMs, fadeRange},
		{"motion.transition_ms", tf.Motion.TransitionMs, transitionRange},
	} {
		if step.got < step.limit[0] || step.got > step.limit[1] {
			return th, errf(CodeMotionRange, "theme."+step.name,
				"%d ms outside DESIGN.md range [%d, %d]",
				step.got, step.limit[0], step.limit[1])
		}
	}
	if math.IsNaN(tf.Motion.PulseHz) || math.IsInf(tf.Motion.PulseHz, 0) ||
		tf.Motion.PulseHz < 0 || tf.Motion.PulseHz > maxPulseHz {
		return th, errf(CodeMotionRange, "theme.motion.pulse_hz",
			"%v outside range [0, %v] (photosensitivity cap)", tf.Motion.PulseHz, maxPulseHz)
	}
	th.Motion = Motion{
		Tween:      time.Duration(tf.Motion.TweenMs) * time.Millisecond,
		Fade:       time.Duration(tf.Motion.FadeMs) * time.Millisecond,
		Transition: time.Duration(tf.Motion.TransitionMs) * time.Millisecond,
		PulseHz:    tf.Motion.PulseHz,
	}
	night, err := validateNight(tf.Night)
	if err != nil {
		return th, err
	}
	th.Night = night
	return th, nil
}

// The night light's bounds: the white point from candlelight to daylight, and the
// ramps must both fit inside the span.
const (
	minKelvin = 1000
	maxKelvin = 6500
)

// validateNight checks the night light's schedule. A disabled or absent section is a
// wall without one.
func validateNight(nf nightFile) (Night, error) {
	if !nf.Enabled {
		return Night{}, nil
	}
	from, err := parseClock(nf.From)
	if err != nil {
		return Night{}, errf(CodeNight, "theme.night.from", "%v", err)
	}
	to, err := parseClock(nf.To)
	if err != nil {
		return Night{}, errf(CodeNight, "theme.night.to", "%v", err)
	}
	if from == to {
		return Night{}, errf(CodeNight, "theme.night", "from and to are the same minute")
	}
	if nf.Kelvin < minKelvin || nf.Kelvin > maxKelvin {
		return Night{}, errf(CodeNight, "theme.night.kelvin", "%d outside [%d, %d]", nf.Kelvin, minKelvin, maxKelvin)
	}
	if nf.RampMinutes < 0 {
		return Night{}, errf(CodeNight, "theme.night.ramp_minutes", "%d is negative", nf.RampMinutes)
	}
	if span := (to - from + 24*60) % (24 * 60); 2*nf.RampMinutes > span {
		return Night{}, errf(CodeNight, "theme.night.ramp_minutes",
			"two ramps of %d min do not fit a span of %d min", nf.RampMinutes, span)
	}
	return Night{Enabled: true, From: from, To: to, Kelvin: float64(nf.Kelvin),
		Ramp: time.Duration(nf.RampMinutes) * time.Minute}, nil
}

// parseClock reads "HH:MM" as minutes after midnight.
func parseClock(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a clock time HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func validateLayout(lf layoutFile) (Layout, error) {
	var lo Layout
	lo.CanvasW, lo.CanvasH = lf.Canvas.Width, lf.Canvas.Height
	if lo.CanvasW < 320 || lo.CanvasW > 7680 || lo.CanvasH < 240 || lo.CanvasH > 4320 {
		return lo, errf(CodeLayoutCanvas, "layout.canvas",
			"%dx%d outside sane range (320x240 .. 7680x4320)", lo.CanvasW, lo.CanvasH)
	}
	lo.Columns, lo.Rows = lf.Grid.Columns, lf.Grid.Rows
	if lo.Columns < 1 || lo.Columns > 64 || lo.Rows < 1 || lo.Rows > 64 {
		return lo, errf(CodeLayoutGrid, "layout.grid",
			"%dx%d outside sane range (1..64 each)", lo.Columns, lo.Rows)
	}
	lo.Gutter = lf.Grid.Gutter
	if lo.Gutter < 0 || lo.Gutter > 64 {
		return lo, errf(CodeLayoutGrid, "layout.grid.gutter", "%d outside sane range (0..64)", lo.Gutter)
	}
	if len(lf.Panes) == 0 {
		return lo, errf(CodeLayoutEmpty, "layout.panes", "no panes enabled")
	}

	seen := make(map[string]bool, len(lf.Panes))
	for i, p := range lf.Panes {
		field := fmt.Sprintf("layout.panes[%d]", i)
		if strings.TrimSpace(p.ID) == "" {
			return lo, errf(CodePaneID, field, "missing pane id")
		}
		if seen[p.ID] {
			return lo, errf(CodePaneDuplicate, field, "duplicate pane id %q", p.ID)
		}
		seen[p.ID] = true
		known := false
		for _, k := range KnownPaneKinds {
			if p.Kind == k {
				known = true
				break
			}
		}
		if !known {
			return lo, errf(CodePaneKind, field+".kind",
				"unknown pane kind %q (known: %s)", p.Kind, strings.Join(KnownPaneKinds, ", "))
		}
		r := GridRect{Col: p.Rect["col"], Row: p.Rect["row"], W: p.Rect["w"], H: p.Rect["h"]}
		if r.Col < 0 || r.Row < 0 || r.W < 1 || r.H < 1 ||
			r.Col+r.W > lo.Columns || r.Row+r.H > lo.Rows {
			return lo, errf(CodeLayoutRect, field+".rect",
				"{col:%d row:%d w:%d h:%d} outside %dx%d grid",
				r.Col, r.Row, r.W, r.H, lo.Columns, lo.Rows)
		}
		lo.Panes = append(lo.Panes, PaneSpec{
			ID: p.ID, Kind: p.Kind, Rect: r, Options: p.Options,
		})
	}

	// The atmosphere layer toggle is explicit (DESIGN §0 layer 1): absence
	// is a config error, not a silent default.
	if lf.Atmosphere == nil {
		return lo, errf(CodeAtmosphere, "layout.atmosphere",
			"missing atmosphere layer flag (true/false)")
	}
	lo.Atmosphere = *lf.Atmosphere

	// Persistent chrome: ids must exist in the pane table.
	for i, id := range lf.Chrome {
		if !seen[id] {
			return lo, errf(CodeChromeUnknown,
				fmt.Sprintf("layout.chrome[%d]", i), "unknown pane id %q", id)
		}
		lo.Chrome = append(lo.Chrome, id)
	}

	// Pages: exactly one (rotation is retired), non-empty, known panes; every
	// non-chrome pane must be placed on it (enabled == placed).
	if len(lf.Pages) != 1 {
		return lo, errf(CodePageCount, "layout.pages",
			"%d pages defined, want exactly one (page rotation is retired)", len(lf.Pages))
	}
	placed := make(map[string]bool, len(seen))
	for _, id := range lf.Chrome {
		placed[id] = true
	}
	for i, p := range lf.Pages {
		field := fmt.Sprintf("layout.pages[%d]", i)
		if strings.TrimSpace(p.ID) == "" {
			return lo, errf(CodePageID, field, "missing page id")
		}
		if len(p.Panes) == 0 {
			return lo, errf(CodePageEmpty, field+".panes", "page %q has no panes", p.ID)
		}
		for _, id := range p.Panes {
			if !seen[id] {
				return lo, errf(CodePageUnknown, field+".panes",
					"unknown pane id %q on page %q", id, p.ID)
			}
			placed[id] = true
		}
		lo.Pages = append(lo.Pages, PageSpec{ID: p.ID, Panes: append([]string(nil), p.Panes...)})
	}
	for _, p := range lo.Panes {
		if !placed[p.ID] {
			return lo, errf(CodePaneUnplaced, "layout.panes",
				"pane %q is enabled but on no page and not chrome", p.ID)
		}
	}

	return lo, nil
}

// RectPx maps a pane's grid rect onto the pixel canvas (resolution independent
// composition, DESIGN.md section 6): the grid spans the canvas inside half a gutter,
// and each rect gives up half a gutter on every side, so panes float a gutter apart
// and a gutter from the edge.
func (l Layout) RectPx(r GridRect) render.Rect {
	g := l.Gutter
	w, h := l.CanvasW-g, l.CanvasH-g
	x0 := g/2 + r.Col*w/l.Columns
	y0 := g/2 + r.Row*h/l.Rows
	x1 := g/2 + (r.Col+r.W)*w/l.Columns
	y1 := g/2 + (r.Row+r.H)*h/l.Rows
	return render.Rect{X: x0 + g/2, Y: y0 + g/2, W: x1 - x0 - g, H: y1 - y0 - g}
}
