// Package config loads and validates the shadow-wall's theme and layout
// (PLAN.md: visual changes are config, hot-reloaded on SIGHUP, no rebuild).
//
// Format decision (M2.1): JSON via the standard library — no TOML parser
// exists in the module cache and the build is offline with zero Go-module
// deps for this package. Files: theme.json + layout.json in the config dir.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// Precise error codes (stable strings; tests assert them).
const (
	CodeIO            = "E_CFG_IO"
	CodeParse         = "E_CFG_PARSE"
	CodeThemeColor    = "E_THEME_COLOR"
	CodeThemeFont     = "E_THEME_FONT"
	CodeTypeFloor     = "E_THEME_TYPE_FLOOR"
	CodeMotionRange   = "E_THEME_MOTION_RANGE"
	CodeNight         = "E_THEME_NIGHT"
	CodeLayoutCanvas  = "E_LAYOUT_CANVAS"
	CodeLayoutGrid    = "E_LAYOUT_GRID"
	CodeLayoutRect    = "E_LAYOUT_RECT"
	CodePaneID        = "E_LAYOUT_PANE_ID"
	CodePaneDuplicate = "E_LAYOUT_PANE_DUPLICATE"
	CodePaneKind      = "E_LAYOUT_PANE_KIND"
	CodeLayoutEmpty   = "E_LAYOUT_EMPTY"
	CodeChromeUnknown = "E_LAYOUT_CHROME_UNKNOWN"
	CodePageID        = "E_LAYOUT_PAGE_ID"
	CodePageEmpty     = "E_LAYOUT_PAGE_EMPTY"
	CodePageUnknown   = "E_LAYOUT_PAGE_UNKNOWN_PANE"
	CodePaneUnplaced  = "E_LAYOUT_PANE_UNPLACED"
	CodePageCount     = "E_LAYOUT_PAGE_COUNT"
	CodeAtmosphere    = "E_LAYOUT_ATMOSPHERE"
)

// Error is a coded config failure naming the offending field.
type Error struct {
	Code  string
	Field string
	Msg   string
}

func (e *Error) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("%s %s: %s", e.Code, e.Field, e.Msg)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

func errf(code, field, format string, args ...any) *Error {
	return &Error{Code: code, Field: field, Msg: fmt.Sprintf(format, args...)}
}

// KnownPaneKinds lists the pane kinds layout.json may enable.
var KnownPaneKinds = []string{
	"chrome.header", "chrome.alerts", "chrome.feed",
	"command.hero", "roster.roster",
	"desk.console", "field.console",
	"recent.list",   // RECENT // ORDERS & PAYMENTS (operator top signal)
	"backends.list", // BACKENDS segmented list (round 10: one pane, four rows)
	"web.sites",     // WEB: the sites one at a time, cycling (M12)
}

// TypeScale is the type ladder in pixels at 1200p (DESIGN.md section 2). Micro is
// the wall's floor: nothing renders below it.
type TypeScale struct {
	Hero   int
	Strip  int
	Title  int
	Detail int
	Micro  int
	Value  int // bold header/instrument values (round 6)
}

// Motion holds the DESIGN.md §4 durations.
type Motion struct {
	Tween      time.Duration // number tween, 300–600 ms, ease-out cubic
	Fade       time.Duration // status color cross-fade, ~200 ms
	Transition time.Duration // pane/page slide + fade, 400–700 ms
	PulseHz    float64       // ambient liveness, <= 0.5 Hz
}

// Theme is the validated runtime theme (semantic color roles, DESIGN §3).
type Theme struct {
	Variant    string // background variant name ("" = explicit hex)
	Background render.Color
	Hero       render.Color // bright warm-white (hero numerals)
	Surface    render.Color
	Hairline   render.Color
	OK         render.Color
	Active     render.Color
	Warn       render.Color
	Crit       render.Color
	Stale      render.Color
	Text       render.Color
	TextDim    render.Color
	Cool       render.Color // the cool identity tint: SYS and the second card on the rail, the room's second light
	Notable    render.Color // good news worth the eye: orders, payments, inquiries, the NEW count; the room's warm light
	TypeScale  TypeScale
	Motion     Motion
	Night      Night
	Fonts      map[string]string // role → font file[#instance]: display | data | label | value
}

// Night is the wall's night light (DESIGN §3): between From and To the whole frame is
// multiplied by the blackbody color of Kelvin, the way Redshift and a phone's night
// light cut the blue in the evening, ramping in over Ramp after From and out over Ramp
// before To. The span may cross midnight.
type Night struct {
	Enabled  bool
	From, To int           // minutes after local midnight
	Kelvin   float64       // the night's white point; 6500 is daylight, no shift
	Ramp     time.Duration // the fade at each edge of the span
}

// Strength is how far into the night the wall is at now, in [0,1]: 0 by day, 1 in
// the night, between them on the ramps.
func (n Night) Strength(now time.Time) float64 {
	if !n.Enabled {
		return 0
	}
	const day = 24 * 60
	minute := float64(now.Hour()*60+now.Minute()) + float64(now.Second())/60
	span := float64((n.To - n.From + day) % day)
	since := math.Mod(minute-float64(n.From)+day, day)
	if span == 0 || since >= span {
		return 0
	}
	ramp := n.Ramp.Minutes()
	if ramp <= 0 {
		return 1
	}
	return math.Min(1, math.Min(since/ramp, (span-since)/ramp))
}

// GridRect is a pane rect in grid module units.
type GridRect struct {
	Col, Row int
	W, H     int
}

// PaneSpec is one enabled pane's placement and options.
type PaneSpec struct {
	ID      string
	Kind    string
	Rect    GridRect
	Options map[string]string
}

// PageSpec is the wall's one page: a named set of scene panes.
type PageSpec struct {
	ID    string
	Panes []string
}

// Layout is the validated runtime layout: persistent chrome, the wall's one
// page (rotation is retired; config.Load refuses anything but one), and the
// pane table.
type Layout struct {
	CanvasW, CanvasH int
	Columns, Rows    int
	Gutter           int      // px between panes and around the canvas edge
	Atmosphere       bool     // draw the DESIGN §0 atmosphere layer
	Chrome           []string // persistent pane ids, drawn over the page
	Panes            []PaneSpec
	Pages            []PageSpec
}

// Config is one validated theme + layout pair.
type Config struct {
	Theme  Theme
	Layout Layout
}

// ---- wire format (JSON field names are the public config contract) ----

type themeFile struct {
	Background string            `json:"background"`
	Surface    string            `json:"surface"`
	Hairline   string            `json:"hairline"`
	Colors     map[string]string `json:"colors"`
	TypeScale  struct {
		Hero   int `json:"hero"`
		Strip  int `json:"strip"`
		Title  int `json:"title"`
		Detail int `json:"detail"`
		Micro  int `json:"micro"`
		Value  int `json:"value"`
	} `json:"type_scale"`
	Fonts  map[string]string `json:"fonts"`
	Motion struct {
		TweenMs      int     `json:"tween_ms"`
		FadeMs       int     `json:"fade_ms"`
		TransitionMs int     `json:"transition_ms"`
		PulseHz      float64 `json:"pulse_hz"`
	} `json:"motion"`
	Night nightFile `json:"night"`
}

// nightFile is the night light on the wire: a schedule in local clock time.
type nightFile struct {
	Enabled     bool   `json:"enabled"`
	From        string `json:"from"` // "HH:MM"
	To          string `json:"to"`
	Kelvin      int    `json:"kelvin"`
	RampMinutes int    `json:"ramp_minutes"`
}

type layoutFile struct {
	Canvas struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"canvas"`
	Grid struct {
		Columns int `json:"columns"`
		Rows    int `json:"rows"`
		Gutter  int `json:"gutter"`
	} `json:"grid"`
	Chrome     []string `json:"chrome"`
	Atmosphere *bool    `json:"atmosphere"` // scene atmosphere layer (DESIGN §0)
	Panes      []struct {
		ID      string            `json:"id"`
		Kind    string            `json:"kind"`
		Rect    map[string]int    `json:"rect"`
		Options map[string]string `json:"options"`
	} `json:"panes"`
	Pages []struct {
		ID    string   `json:"id"`
		Panes []string `json:"panes"`
	} `json:"pages"`
}

// Load reads and validates theme.json + layout.json from dir.
func Load(dir string) (Config, error) {
	var cfg Config
	tf, err := readJSON[themeFile](filepath.Join(dir, "theme.json"))
	if err != nil {
		return cfg, err
	}
	theme, err := validateTheme(tf)
	if err != nil {
		return cfg, err
	}
	lf, err := readJSON[layoutFile](filepath.Join(dir, "layout.json"))
	if err != nil {
		return cfg, err
	}
	layout, err := validateLayout(lf)
	if err != nil {
		return cfg, err
	}
	cfg.Theme, cfg.Layout = theme, layout
	return cfg, nil
}

func readJSON[T any](path string) (T, error) {
	var v T
	data, err := os.ReadFile(path)
	if err != nil {
		return v, &Error{Code: CodeIO, Field: path, Msg: err.Error()}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, &Error{Code: CodeParse, Field: path, Msg: err.Error()}
	}
	return v, nil
}
