package pane

import "github.com/nextark/mg3-core/views/shadowwall/internal/render"

// HeroLines is the fixed line buffer of HeroWrap (allocation-free).
type HeroLines struct {
	Lines [8]string
	N     int
}

// HeroWrap wraps s word-safely into at most maxLines lines at atlas a
// within maxW. Words are never split: if a single word alone exceeds
// maxW the wrap fails and the caller must shrink the face (round 7 —
// mid-word cuts like "BACKKE/ND" are banned). maxLines <= 0 bounds the
// line count by HeroLines alone. Lines are substring views;
// allocation-free.
func HeroWrap(a *render.Atlas, s string, maxW, maxLines int) (out HeroLines, ok bool) {
	if a == nil || s == "" {
		return out, false
	}
	capN := maxLines
	if capN <= 0 || capN > len(out.Lines) {
		capN = len(out.Lines)
	}
	sp := a.MeasureString(" ")
	lineStart, lineEnd, lineW := 0, 0, 0
	flush := func() bool {
		if out.N >= capN {
			return false
		}
		out.Lines[out.N] = s[lineStart:lineEnd]
		out.N++
		return true
	}
	for i := 0; i <= len(s); {
		j := i
		for j < len(s) && s[j] == ' ' {
			j++
		}
		k := j
		for k < len(s) && s[k] != ' ' {
			k++
		}
		if j == k {
			break
		}
		w := a.MeasureString(s[j:k])
		if w > maxW {
			return out, false // one word too wide: shrink, never split
		}
		switch {
		case lineW == 0:
			lineStart, lineEnd, lineW = j, k, w
		case lineW+sp+w <= maxW:
			lineEnd, lineW = k, lineW+sp+w
		default:
			if !flush() {
				return out, false
			}
			lineStart, lineEnd, lineW = j, k, w
		}
		i = k
	}
	if lineW > 0 {
		if !flush() {
			return out, false
		}
	}
	return out, out.N > 0
}

// HeroFace is the face DrawHeroFit sets s in: the largest stepped face whose word-safe
// wrap fits slot.W in at most maxLines lines and the slot's height, with the wrap. ok
// is false when even the smallest face cannot hold it.
func HeroFace(font *render.Font, s string, slot render.Rect, maxLines int) (*render.Atlas, HeroLines, bool) {
	if font == nil || slot.Empty() {
		return nil, HeroLines{}, false
	}
	for _, px := range font.Sizes() { // largest first
		at := font.Atlas(px)
		if at == nil {
			continue
		}
		w, ok := HeroWrap(at, s, slot.W, maxLines)
		if !ok || w.N*at.LineHeight > slot.H {
			continue
		}
		return at, w, true
	}
	return nil, HeroLines{}, false
}

// DrawHeroFit draws the hero state word fit-to-pane: the largest stepped
// face whose word-safe wrap fits slot.W in at most maxLines lines AND the
// slot height, vertically centered in its slot (round 7). Returns the
// atlas used and the y below the last line. The hero can never draw
// outside its slot: when even the smallest face fails, the word is
// ellipsized into the slot instead.
func (b *Base) DrawHeroFit(c render.Canvas, font *render.Font, s string,
	slot render.Rect, maxLines int, col render.Color, glow *render.Sprite,
	strength float64) (*render.Atlas, int) {
	if font == nil || slot.Empty() {
		return nil, slot.Y
	}
	a, wrap, ok := HeroFace(font, s, slot, maxLines)
	if !ok { // pathological slot: smallest face, truncated to fit
		sizes := font.Sizes()
		a = font.Atlas(sizes[len(sizes)-1])
		if a == nil {
			return nil, slot.Y
		}
		render.DrawFit(c, a, s, slot.X, slot.Y, slot.W, col)
		return a, slot.Y + a.LineHeight
	}
	y := slot.Y + (slot.H-wrap.N*a.LineHeight)/2
	for i := 0; i < wrap.N; i++ {
		render.GlowText(c, a, wrap.Lines[i], slot.X, y, col, glow, strength)
		y += a.LineHeight
	}
	return a, y
}

// DrawFitBlock draws a word-safe wrapped message block fitted to the
// slot: the largest stepped face whose wrap fits slot.W AND the slot
// height (any number of lines). Unlike DrawHeroFit the block is
// top-aligned (editorial copy, not a glance number). Returns the y below
// the block. Allocation-free.
func (b *Base) DrawFitBlock(c render.Canvas, font *render.Font, s string,
	slot render.Rect, col render.Color, glow *render.Sprite,
	strength float64) int {
	if font == nil || slot.Empty() {
		return slot.Y
	}
	sizes := font.Sizes()
	var a *render.Atlas
	var wrap HeroLines
	for _, px := range sizes {
		at := font.Atlas(px)
		if at == nil {
			continue
		}
		w, ok := HeroWrap(at, s, slot.W, 0)
		if !ok || w.N*at.LineHeight > slot.H {
			continue
		}
		a, wrap = at, w
		break
	}
	if a == nil {
		a = font.Atlas(sizes[len(sizes)-1])
		if a == nil {
			return slot.Y
		}
		render.DrawFit(c, a, s, slot.X, slot.Y, slot.W, col)
		return slot.Y + a.LineHeight
	}
	y := slot.Y
	for i := 0; i < wrap.N; i++ {
		if glow != nil && strength > 0 {
			render.GlowText(c, a, wrap.Lines[i], slot.X, y, col, glow, strength)
		} else {
			c.DrawText(a, wrap.Lines[i], slot.X, y, col)
		}
		y += a.LineHeight
	}
	return y
}
