package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

const goodTheme = `{
  "background": "#0a0d12",
  "surface": "#121822",
  "hairline": "#232b38",
  "colors": {
    "hero": "#eee7dd",
    "ok": "#c4cbcf", "active": "#dfe6ec", "warn": "#d9a15c",
    "crit": "#c25c52", "stale": "#707984",
    "text": "#dde3ea", "text_dim": "#98a1ac", "cool": "#6f9fe0", "notable": "#f0b45a"
  },
  "type_scale": { "hero": 196, "strip": 48, "title": 32, "detail": 34, "micro": 28, "value": 64 },
  "motion": { "tween_ms": 450, "fade_ms": 200, "transition_ms": 550, "pulse_hz": 0.25 }
}`

const goodLayout = `{
  "canvas": { "width": 1920, "height": 1200 },
  "grid": { "columns": 12, "rows": 8 },
  "atmosphere": true,
  "chrome": ["hdr"],
  "panes": [
    { "id": "hdr", "kind": "chrome.header",
      "rect": { "col": 0, "row": 0, "w": 12, "h": 1 } },
    { "id": "hero", "kind": "command.hero",
      "rect": { "col": 1, "row": 1, "w": 6, "h": 4 },
      "options": { "card": "card-a" } }
  ],
  "pages": [
    { "id": "pulse", "panes": ["hero"] }
  ]
}`

func writeConfig(t *testing.T, theme, layout string) string {
	t.Helper()
	dir := t.TempDir()
	if theme != "" {
		if err := os.WriteFile(filepath.Join(dir, "theme.json"), []byte(theme), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if layout != "" {
		if err := os.WriteFile(filepath.Join(dir, "layout.json"), []byte(layout), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error %s, got nil", code)
	}
	ce, ok := err.(*Error)
	if !ok {
		t.Fatalf("want *config.Error, got %T: %v", err, err)
	}
	if ce.Code != code {
		t.Fatalf("want code %s, got %s (%v)", code, ce.Code, err)
	}
}

func TestLoadValid(t *testing.T) {
	cfg, err := Load(writeConfig(t, goodTheme, goodLayout))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Theme.TypeScale.Hero != 196 || cfg.Theme.TypeScale.Detail != 34 {
		t.Errorf("type scale = %+v", cfg.Theme.TypeScale)
	}
	if cfg.Theme.Motion.Tween.Milliseconds() != 450 {
		t.Errorf("motion = %+v", cfg.Theme.Motion)
	}
	if len(cfg.Layout.Panes) != 2 || cfg.Layout.Panes[1].Options["card"] != "card-a" {
		t.Errorf("layout panes = %+v", cfg.Layout.Panes)
	}
	if len(cfg.Layout.Chrome) != 1 || cfg.Layout.Chrome[0] != "hdr" {
		t.Errorf("chrome = %v", cfg.Layout.Chrome)
	}
	if len(cfg.Layout.Pages) != 1 || cfg.Layout.Pages[0].ID != "pulse" {
		t.Errorf("pages = %+v", cfg.Layout.Pages)
	}
	if r := cfg.Layout.RectPx(cfg.Layout.Panes[1].Rect); r.W != 960 || r.H != 600 {
		t.Errorf("RectPx = %+v", r)
	}
}

// The shipped default config must itself validate (a validator that
// rejects the config we ship would be a broken validator).
func TestShippedConfigIsValid(t *testing.T) {
	dir := filepath.Join("..", "..", "config") // views/shadowwall/config
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("shipped config invalid: %v", err)
	}
	if len(cfg.Layout.Pages) != 1 {
		t.Fatalf("shipped layout has %d pages, want exactly one", len(cfg.Layout.Pages))
	}
}

func TestValidationCodes(t *testing.T) {
	cases := []struct {
		name          string
		theme, layout string
		code          string
	}{
		{"missing theme file", "", goodLayout, CodeIO},
		{"malformed json", "{ nope", goodLayout, CodeParse},
		{"unknown field", `{"background":"#000000","bogus":1}`, goodLayout, CodeParse},
		{"bad color", strings.Replace(goodTheme, "#c4cbcf", "green", 1),
			goodLayout, CodeThemeColor},
		{"missing color", strings.Replace(goodTheme, `"ok": "#c4cbcf",`, "", 1),
			goodLayout, CodeThemeColor},
		{"hero below floor", strings.Replace(goodTheme, `"hero": 196`, `"hero": 120`, 1),
			goodLayout, CodeTypeFloor},
		{"detail below floor", strings.Replace(goodTheme, `"detail": 34`, `"detail": 12`, 1),
			goodLayout, CodeTypeFloor},
		{"tween out of range", strings.Replace(goodTheme, `"tween_ms": 450`, `"tween_ms": 700`, 1),
			goodLayout, CodeMotionRange},
		{"pulse over cap", strings.Replace(goodTheme, `"pulse_hz": 0.25`, `"pulse_hz": 3`, 1),
			goodLayout, CodeMotionRange},
		{"rect out of grid", goodTheme,
			strings.Replace(goodLayout, `"w": 6`, `"w": 12`, 1), CodeLayoutRect},
		{"unknown pane kind", goodTheme,
			strings.Replace(goodLayout, `"kind": "command.hero"`, `"kind": "weather"`, 1), CodePaneKind},
		{"duplicate pane id", goodTheme,
			`{ "canvas": { "width": 1920, "height": 1200 },
			   "grid": { "columns": 12, "rows": 8 },
			   "atmosphere": true,
			   "chrome": ["hdr"],
			   "panes": [
			     { "id": "hdr", "kind": "chrome.header", "rect": { "col": 0, "row": 0, "w": 12, "h": 1 } },
			     { "id": "hdr", "kind": "command.hero", "rect": { "col": 0, "row": 1, "w": 2, "h": 2 } }
			   ],
			   "pages": [ { "id": "pulse", "panes": ["hdr"] } ] }`, CodePaneDuplicate},
		{"empty panes", goodTheme,
			`{ "canvas": { "width": 1920, "height": 1200 },
			   "grid": { "columns": 12, "rows": 8 },
			   "atmosphere": true,
			   "chrome": [], "panes": [], "pages": [] }`, CodeLayoutEmpty},
		{"chrome unknown pane", goodTheme,
			strings.Replace(goodLayout, `"chrome": ["hdr"]`, `"chrome": ["nope"]`, 1),
			CodeChromeUnknown},
		{"page unknown pane", goodTheme,
			strings.Replace(goodLayout, `"panes": ["hero"]`, `"panes": ["nope"]`, 1),
			CodePageUnknown},
		{"no pages", goodTheme,
			strings.Replace(goodLayout, `[
    { "id": "pulse", "panes": ["hero"] }
  ]`, `[]`, 1), CodePageCount},
		{"two pages (rotation is retired)", goodTheme,
			strings.Replace(goodLayout, `{ "id": "pulse", "panes": ["hero"] }`,
				`{ "id": "pulse", "panes": ["hero"] }, { "id": "alt", "panes": ["hero"] }`, 1), CodePageCount},
		{"retired cycle block", goodTheme,
			strings.Replace(goodLayout, `"atmosphere": true,`,
				`"atmosphere": true, "cycle": { "hold_ms": 12000 },`, 1), CodeParse},
		{"retired pane kind", goodTheme,
			strings.Replace(goodLayout, `"kind": "command.hero"`, `"kind": "flow.scene"`, 1), CodePaneKind},
		{"unplaced pane", goodTheme,
			strings.Replace(goodLayout, `  "pages": [
    { "id": "pulse", "panes": ["hero"] }
  ]`, `  "pages": [
    { "id": "pulse", "panes": [] }
  ]`, 1), CodePageEmpty},
		{"atmosphere flag missing", goodTheme,
			strings.Replace(goodLayout, `"atmosphere": true,`, ``, 1), CodeAtmosphere},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.theme, tc.layout))
			wantCode(t, err, tc.code)
		})
	}
}

// A pane enabled but placed on no page and not chrome must be rejected:
// enable == placed (precise code, not a silent orphan).
func TestUnplacedPaneRejected(t *testing.T) {
	layout := `{
	  "canvas": { "width": 1920, "height": 1200 },
	  "grid": { "columns": 12, "rows": 8 },
	  "atmosphere": true,
	  "chrome": ["hdr"],
	  "panes": [
	    { "id": "hdr", "kind": "chrome.header", "rect": { "col": 0, "row": 0, "w": 12, "h": 1 } },
	    { "id": "hero", "kind": "command.hero", "rect": { "col": 0, "row": 1, "w": 2, "h": 2 } },
	    { "id": "orphan", "kind": "command.hero", "rect": { "col": 2, "row": 1, "w": 2, "h": 2 } }
	  ],
	  "pages": [ { "id": "pulse", "panes": ["hero"] } ]
	}`
	_, err := Load(writeConfig(t, goodTheme, layout))
	wantCode(t, err, CodePaneUnplaced)
}

func TestManagerReloadKeepsOldOnMalformed(t *testing.T) {
	dir := writeConfig(t, goodTheme, goodLayout)
	m, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, gen := m.Current()

	if err := os.WriteFile(filepath.Join(dir, "theme.json"), []byte("{ broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = m.Reload()
	wantCode(t, err, CodeParse)

	after, gen2 := m.Current()
	if gen2 != gen {
		t.Fatalf("generation moved on failed reload: %d → %d", gen, gen2)
	}
	if !reflect.DeepEqual(after.Theme, before.Theme) {
		t.Fatal("failed reload replaced the running theme")
	}
}

func TestManagerReloadSwaps(t *testing.T) {
	dir := writeConfig(t, goodTheme, goodLayout)
	m, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, gen := m.Current()

	tweaked := strings.Replace(goodTheme, `"hero": 196`, `"hero": 190`, 1)
	tweaked = strings.Replace(tweaked, `"background": "#0a0d12"`, `"background": "#101018"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "theme.json"), []byte(tweaked), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	cfg, gen2 := m.Current()
	if gen2 != gen+1 {
		t.Fatalf("generation = %d, want %d", gen2, gen+1)
	}
	if cfg.Theme.TypeScale.Hero != 190 || cfg.Theme.Background.R != 0x10 {
		t.Fatalf("reloaded theme = %+v", cfg.Theme)
	}
}

// Round 4 palette: softened body text must still hold DESIGN §1 contrast
// (primary >= 7:1, secondary >= 4.5:1 against the ground).
func TestPaletteContrast(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	ratio := func(a, b render.Color) float64 {
		lin := func(v uint8) float64 {
			f := float64(v) / 255
			if f <= 0.03928 {
				return f / 12.92
			}
			return math.Pow((f+0.055)/1.055, 2.4)
		}
		la := 0.2126*lin(a.R) + 0.7152*lin(a.G) + 0.0722*lin(a.B)
		lb := 0.2126*lin(b.R) + 0.7152*lin(b.G) + 0.0722*lin(b.B)
		if la < lb {
			la, lb = lb, la
		}
		return (la + 0.05) / (lb + 0.05)
	}
	if r := ratio(cfg.Theme.Text, cfg.Theme.Background); r < 7 {
		t.Errorf("body text contrast %.1f:1 < 7:1", r)
	}
	if r := ratio(cfg.Theme.TextDim, cfg.Theme.Background); r < 4.5 {
		t.Errorf("dim text contrast %.1f:1 < 4.5:1", r)
	}
	if r := ratio(cfg.Theme.Hero, cfg.Theme.Background); r < 12 {
		t.Errorf("hero contrast %.1f:1 too low for the hero role", r)
	}
}

// Round 6 theme variants: the ground flips by one word ("oxblood" /
// "graphite"); both render and the warm surface tints stay low-chroma
// (hue-census exempt — they classify grayscale).
func TestThemeVariants(t *testing.T) {
	for _, variant := range []string{"oxblood", "graphite"} {
		src := strings.Replace(goodTheme, `"background": "#0a0d12"`,
			`"background": "`+variant+`"`, 1)
		cfg, err := Load(writeConfig(t, src, goodLayout))
		if err != nil {
			t.Fatalf("variant %s: %v", variant, err)
		}
		if cfg.Theme.Variant != variant {
			t.Fatalf("variant %s not recorded (got %q)", variant, cfg.Theme.Variant)
		}
		// Primary contrast holds on the new ground (DESIGN §1: >= 7:1).
		ratio := themeRatio(cfg.Theme.Text, cfg.Theme.Background)
		if ratio < 7 {
			t.Fatalf("variant %s: body contrast %.1f:1 < 7:1", variant, ratio)
		}
		// Crit red stays distinguishable on the warm ground.
		if variant == "oxblood" {
			r := cfg.Theme.Crit.R
			if r < 200 {
				t.Fatalf("oxblood crit too dull (%d) — must stay bright/sharp", r)
			}
			// Surface tints are low-chroma: hue-census exempt.
			for _, c := range []render.Color{cfg.Theme.Background, cfg.Theme.Surface} {
				if maxChroma(c) >= 24 {
					t.Fatalf("variant %s ground %v not low-chroma (hue exempt requires <24)", variant, c)
				}
			}
		}
	}
}

func maxChroma(c render.Color) int {
	mx, mn := int(c.R), int(c.R)
	for _, v := range []uint8{c.G, c.B} {
		if int(v) > mx {
			mx = int(v)
		}
		if int(v) < mn {
			mn = int(v)
		}
	}
	return mx - mn
}

func themeRatio(a, b render.Color) float64 {
	lin := func(v uint8) float64 {
		f := float64(v) / 255
		if f <= 0.03928 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	lum := func(c render.Color) float64 {
		return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
	}
	la, lb := lum(a), lum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// The theme's font roles reach the running theme: they were decoded and dropped.
func TestShippedThemeCarriesItsFonts(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"display", "data", "label", "value"} {
		if cfg.Theme.Fonts[role] == "" {
			t.Errorf("font role %q lost on the way to the theme", role)
		}
	}
}

// The operator's floor: the smallest text they can read from across the room.
func TestMicroFloorIsTheOperators(t *testing.T) {
	src := strings.Replace(goodTheme, `"micro": 28`, `"micro": 27`, 1)
	_, err := Load(writeConfig(t, src, goodLayout))
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != CodeTypeFloor {
		t.Fatalf("27 px micro: err = %v, want %s", err, CodeTypeFloor)
	}
}

// Panes float a gutter apart and a gutter from the edge, whatever the grid.
func TestRectPxGutters(t *testing.T) {
	l := Layout{CanvasW: 1920, CanvasH: 1200, Columns: 24, Rows: 48, Gutter: 16}
	left := l.RectPx(GridRect{Col: 0, Row: 0, W: 10, H: 48})
	right := l.RectPx(GridRect{Col: 10, Row: 0, W: 14, H: 48})
	if left.X != 16 || left.Y != 16 {
		t.Errorf("edge gutter: %+v", left)
	}
	if gap := right.X - (left.X + left.W); gap != 16 {
		t.Errorf("pane gap = %d: %+v %+v", gap, left, right)
	}
	if end := right.X + right.W; end != 1920-16 {
		t.Errorf("right edge = %d", end)
	}
	if bot := left.Y + left.H; bot != 1200-16 {
		t.Errorf("bottom edge = %d", bot)
	}
	// No gutter is the plain grid.
	plain := Layout{CanvasW: 1920, CanvasH: 1200, Columns: 12, Rows: 8}
	if r := plain.RectPx(GridRect{Col: 1, Row: 1, W: 6, H: 4}); r != (render.Rect{X: 160, Y: 150, W: 960, H: 600}) {
		t.Errorf("plain = %+v", r)
	}
}
