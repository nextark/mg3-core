package render

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// InkText records one text draw's ink box: advance width x line box at
// absolute frame coordinates, with the clip rect active at draw time.
type InkText struct {
	X, Y, W, H int
	S          string
	Clip       Rect
	Overlay    bool
	Px         int // the atlas size it drew at
}

// InkTracker wraps a Canvas and records every text draw (the draw path
// knows the advance widths) so composition integrity is assertable:
// no two visible text ink boxes may intersect (overprint) and no text
// ink may cross its clip boundary (clipped glyph = defect; ellipsized
// truncation is fine — it happens before ink placement). Overlay-layer
// text may cover content; content may not cover
// content. Allocation-free on the delegate draw path; the record slice
// grows only in analysis runs.
type InkTracker struct {
	Canvas
	dx, dy  int
	clip    Rect
	overlay bool
	stack   []inkDraw
	deepest int
	Texts   []InkText
	Bars    []Rect // meter-bar rects (text over a bar is a collision)
}

// RecordBar registers a meter bar's rect (called by BarMeter when the
// canvas is ink-aware).
func (t *InkTracker) RecordBar(r Rect) {
	r.X += t.dx
	r.Y += t.dy
	t.Bars = append(t.Bars, r)
}

type inkDraw struct {
	dx, dy  int
	clip    Rect
	overlay bool
}

// NewInkTracker wraps c; the root clip is the full canvas.
func NewInkTracker(c Canvas) *InkTracker {
	return &InkTracker{Canvas: c, clip: Rect{X: 0, Y: 0, W: c.Width(), H: c.Height()}}
}

// SetOverlay marks subsequent draws as overlay-layer (may cover content).
func (t *InkTracker) SetOverlay(on bool) { t.overlay = on }

// Push/Pop/Clip mirror the delegate's draw-state semantics exactly.
func (t *InkTracker) Push(dx, dy int, alpha float64) {
	t.stack = append(t.stack, inkDraw{t.dx, t.dy, t.clip, t.overlay})
	t.deepest = max(t.deepest, len(t.stack))
	t.dx += dx
	t.dy += dy
	t.Canvas.Push(dx, dy, alpha)
}

func (t *InkTracker) Pop() {
	n := len(t.stack) - 1
	if n < 0 {
		return
	}
	st := t.stack[n]
	t.dx, t.dy, t.clip, t.overlay = st.dx, st.dy, st.clip, st.overlay
	t.stack = t.stack[:n]
	t.Canvas.Pop()
}

// Clip takes r in un-translated pane coordinates (like softCanvas.Clip).
func (t *InkTracker) Clip(r Rect) {
	rec := r
	rec.X += t.dx
	rec.Y += t.dy
	t.clip = t.clip.Intersect(rec)
	t.Canvas.Clip(r)
}

func (t *InkTracker) record(s string, px, x, y, w, h int) {
	if s == "" || w <= 0 {
		return
	}
	t.Texts = append(t.Texts, InkText{
		X: x + t.dx, Y: y + t.dy, W: w, H: h, S: s, Clip: t.clip, Overlay: t.overlay, Px: px,
	})
}

// InkBox is the real glyph ink box of a text draw at line-box top (x,y):
// caps start ~0.7em below the top of the line box (baseline sits at
// Ascent) and descenders reach ~0.2em below the baseline. Using the true
// ink — not the typographic line box — keeps innocent line-box
// adjacency between stacked rows from reading as overprint.
func InkBox(atlas *Atlas, x, y, adv int) (int, int, int, int) {
	top := y + atlas.Ascent - atlas.Px*7/10
	h := atlas.Px * 9 / 10
	if h < 1 {
		h = 1
	}
	return x, top, adv, h
}

func (t *InkTracker) DrawText(atlas *Atlas, s string, x, y int, c Color) int {
	adv := t.Canvas.DrawText(atlas, s, x, y, c)
	if atlas != nil {
		ix, iy, iw, ih := InkBox(atlas, x, y, adv)
		t.record(s, atlas.Px, ix, iy, iw, ih)
	}
	return adv
}

func (t *InkTracker) DrawTextBytes(atlas *Atlas, s []byte, x, y int, c Color) int {
	adv := t.Canvas.DrawTextBytes(atlas, s, x, y, c)
	if atlas != nil {
		ix, iy, iw, ih := InkBox(atlas, x, y, adv)
		t.record(string(s), atlas.Px, ix, iy, iw, ih)
	}
	return adv
}

func (t *InkTracker) DrawGlyph(atlas *Atlas, r rune, x, y int, c Color) int {
	adv := t.Canvas.DrawGlyph(atlas, r, x, y, c)
	if atlas != nil {
		ix, iy, iw, ih := InkBox(atlas, x, y, adv)
		t.record(string(r), atlas.Px, ix, iy, iw, ih)
	}
	return adv
}

// Violations reports every integrity failure in the recorded ink:
// clipped ink (text crossing its clip boundary), overprints (two
// visible text boxes intersecting) and values on meter bars (text ink
// intersecting a BarMeter rect). Overlay-layer text is exempt from
// overprints but still must stay inside its own clip.
func (t *InkTracker) Violations() []string {
	var out []string
	if t.deepest >= stackDepth {
		out = append(out, fmt.Sprintf("nesting: %d groups inside the frame's base, the canvas holds %d",
			t.deepest, stackDepth-1))
	}
	for i := range t.Texts {
		a := &t.Texts[i]
		if a.X < a.Clip.X || a.Y < a.Clip.Y ||
			a.X+a.W > a.Clip.X+a.Clip.W || a.Y+a.H > a.Clip.Y+a.Clip.H {
			out = append(out, fmt.Sprintf(
				"clip: %q ink (%d,%d %dx%d) crosses clip (%d,%d %dx%d)",
				a.S, a.X, a.Y, a.W, a.H, a.Clip.X, a.Clip.Y, a.Clip.W, a.Clip.H))
		}
		for j := i + 1; j < len(t.Texts); j++ {
			b := &t.Texts[j]
			if a.Overlay || b.Overlay {
				continue
			}
			if a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H {
				out = append(out, fmt.Sprintf(
					"overprint: %q (%d,%d %dx%d) x %q (%d,%d %dx%d)",
					a.S, a.X, a.Y, a.W, a.H, b.S, b.X, b.Y, b.W, b.H))
			}
		}
		for k := range t.Bars {
			bar := t.Bars[k]
			if a.X < bar.X+bar.W && bar.X < a.X+a.W && a.Y < bar.Y+bar.H && bar.Y < a.Y+a.H {
				out = append(out, fmt.Sprintf(
					"on-bar: %q (%d,%d %dx%d) over meter bar (%d,%d %dx%d)",
					a.S, a.X, a.Y, a.W, a.H, bar.X, bar.Y, bar.W, bar.H))
			}
		}
	}
	return out
}

// debugLeak matches developer residue that must never reach the wall:
// tween durations, motion/layout numbers, internal identifiers.
var debugLeak = regexp.MustCompile(
	`(?i)tween|fade|transition|alloc|goroutine|\bpx\b|\d\s*ms\b|\b0x[0-9a-f]+\b|\b[a-z0-9]+_[a-z0-9_]+\b`)

// InkStringOK reports whether a rendered string is wall-worthy: an
// allowlisted character set and no debug residue (no TWEEN, no raw
// millisecond/px numbers, no internal ids).
func InkStringOK(s string) bool {
	if debugLeak.MatchString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r):
		case strings.ContainsRune("…·—–:%°/.,-()×_+!#&'\"<>=^@~*|\\[]{}▸", r):
		default:
			return false
		}
	}
	return true
}
