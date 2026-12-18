package render

import (
	"math"
	"unicode/utf8"
)

// Glyph is one rasterized glyph's placement inside an atlas bitmap.
// BearingY is the distance from the baseline up to the glyph's top edge;
// BearingX is the left side bearing. All values are pixels at Atlas.Px size.
type Glyph struct {
	X, Y, W, H int
	Advance    int
	BearingX   int
	BearingY   int
}

// Atlas is a shelf-packed A8 coverage bitmap of one font rasterized at
// one pixel size. The GPU backend uploads Pix as a GL_ALPHA texture.
type Atlas struct {
	Px             int
	Ascent         int
	Descent        int
	LineHeight     int
	W, H           int
	Pix            []byte // A8 coverage, len = W*H
	Glyphs         map[rune]Glyph
	MissingAdvance int // advance used for runes absent from the atlas
}

// Font holds atlases for one font file at the sizes a layout needs.
type Font struct {
	Path  string
	sizes map[int]*Atlas
	order []int // rasterized sizes, largest first (read-only)
}

// DefaultRunes is the glyph set rasterized into every atlas: printable
// ASCII plus the typographic characters the wall draws (relative times,
// separators, units).
func DefaultRunes() []rune {
	rs := make([]rune, 0, 110)
	for r := rune(32); r <= 126; r++ {
		rs = append(rs, r)
	}
	// The no-break space binds a number to its unit so a row never wraps between them.
	return append(rs, '·', '—', '–', '°', '…', '×', '±', '→', '≥', '≤', '▸', '\u00a0')
}

// triW/triH/triPix synthesize the design's ▸ (U+25B8, a solid
// right-pointing triangle) as vector ink at size px. Text faces rarely
// ship the glyph (they pack a .notdef box instead) and the wall's badge
// must read the same in every typeface — so the shape is drawn, not
// rasterized: width 0.35em, height 0.5em, apex right at mid-height.
func triW(px int) int { return px*35/100 + 1 }

// triH is the synthesized triangle's ink height.
func triH(px int) int { return px / 2 }

// triPix is the triangle's A8 coverage, row-major, W = triW. A solid
// right-pointing wedge: base at the left edge, apex at (w-1, mid).
func triPix(px int) []byte {
	w, h := triW(px), triH(px)
	pix := make([]byte, w*h)
	mid := float64(h-1) / 2
	for y := 0; y < h; y++ {
		dy := math.Abs(float64(y) - mid)
		x1 := w - int(dy/(mid+0.5)*float64(w-1)) // right boundary recedes off mid
		for x := 0; x < x1; x++ {
			pix[y*w+x] = 255
		}
	}
	return pix
}

// MeasureBytes returns the pen advance in pixels for s at this size.
func (a *Atlas) MeasureBytes(s []byte) int {
	total := 0
	for len(s) > 0 {
		r, n := decodeRune(s)
		s = s[n:]
		g, ok := a.Glyphs[r]
		if !ok {
			g, ok = a.Glyphs['?']
			if !ok {
				total += a.MissingAdvance
				continue
			}
		}
		total += g.Advance
	}
	return total
}

// MeasureString returns the pen advance in pixels for s at this size
// without allocating (string path for the draw loop).
func (a *Atlas) MeasureString(s string) int {
	total := 0
	for len(s) > 0 {
		r, n := decodeRuneString(s)
		s = s[n:]
		g, ok := a.Glyphs[r]
		if !ok {
			g, ok = a.Glyphs['?']
			if !ok {
				total += a.MissingAdvance
				continue
			}
		}
		total += g.Advance
	}
	return total
}

// Measure returns the pen advance in pixels for s at this size.
func (a *Atlas) Measure(s string) int { return a.MeasureString(s) }

// decodeRune decodes one UTF-8 rune, treating invalid bytes as U+FFFD.
func decodeRune(s []byte) (rune, int) {
	r, n := utf8.DecodeRune(s)
	if r == utf8.RuneError && n <= 1 {
		return '?', 1
	}
	return r, n
}

// decodeRuneString is decodeRune for strings (allocation-free draw path).
func decodeRuneString(s string) (rune, int) {
	r, n := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && n <= 1 {
		return '?', 1
	}
	return r, n
}
