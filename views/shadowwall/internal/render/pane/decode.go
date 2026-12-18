package pane

import (
	"unicode/utf8"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// The decode: a line that arrives resolves glyph by glyph from a scramble, left to
// right, the last glyph settling at DecodeSpan of the run; an unresolved glyph changes
// DecodeRate times over it (the hacker-movie register, kept small).
const (
	scramble   = "ABCDEFGHJKLMNPQRSTUVWXYZ0123456789"
	DecodeSpan = 0.85
	DecodeRate = 28.0
)

// DrawDecode sets s at (x, y) in atlas a with its glyphs resolving as p runs from 0 to
// 1: a glyph still unresolved shows a scramble glyph in dim at the real glyph's
// advance, so the line never shifts. Spaces and separators never scramble.
func DrawDecode(c render.Canvas, a *render.Atlas, x, y int, s string, p float64, col, dim render.Color) {
	n := utf8.RuneCountInString(s)
	pen := x
	tick := int(p * DecodeRate)
	i := 0
	for _, r := range s {
		settle := DecodeSpan * float64(i) / float64(max(n-1, 1))
		if r == ' ' || r == '-' || r == '·' || r == ' ' || p >= settle {
			pen += c.DrawGlyph(a, r, pen, y, col)
		} else {
			c.DrawGlyph(a, rune(scramble[(i*7+tick)%len(scramble)]), pen, y, dim)
			pen += GlyphAdvance(a, r)
		}
		i++
	}
}

// GlyphAdvance is the pen advance of r in a, the atlas's own for a rune it lacks.
func GlyphAdvance(a *render.Atlas, r rune) int {
	if g, ok := a.Glyphs[r]; ok {
		return g.Advance
	}
	return a.MissingAdvance
}

// ScrambleGlyph is the scramble glyph for position i at tick, for a glitch that flips
// one glyph of a settled line.
func ScrambleGlyph(i, tick int) rune { return rune(scramble[(i*7+tick)%len(scramble)]) }
