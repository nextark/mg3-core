// Package render provides the shadow-wall drawing surface: canvas primitives,
// the glyph atlas, and the display backends (memory, software fbdev, GPU).
// Colors are straight (non-premultiplied) 8-bit RGBA; all blending is src-over.
package render

import (
	"errors"
	"strconv"
	"strings"
)

// Color is a straight-alpha 8-bit RGBA color.
type Color struct{ R, G, B, A uint8 }

// RGBA builds a color from 8-bit channels.
func RGBA(r, g, b, a uint8) Color { return Color{r, g, b, a} }

// Lerp interpolates two colors in straight-alpha space.
func Lerp(a, b Color, t float64) Color {
	if t <= 0 {
		return a
	}
	if t >= 1 {
		return b
	}
	return Color{
		R: uint8(float64(a.R) + (float64(b.R)-float64(a.R))*t),
		G: uint8(float64(a.G) + (float64(b.G)-float64(a.G))*t),
		B: uint8(float64(a.B) + (float64(b.B)-float64(a.B))*t),
		A: uint8(float64(a.A) + (float64(b.A)-float64(a.A))*t),
	}
}

// ScaleLum scales a color's luminance (all channels, hue-preserving on
// gamma-encoded values) by f, clamped to [0,1]. Alpha is untouched.
func ScaleLum(c Color, f float64) Color {
	if f <= 0 {
		return Color{0, 0, 0, c.A}
	}
	if f >= 1 {
		return c
	}
	return Color{
		R: uint8(float64(c.R) * f),
		G: uint8(float64(c.G) * f),
		B: uint8(float64(c.B) * f),
		A: c.A,
	}
}

// SatDim desaturates c to its luma gray and dims that by f — the stale
// appearance of a value (DESIGN §5 "keeps its last values in gray").
// Luma-based: dark surfaces darken instead of being lifted toward gray.
func SatDim(c Color, f float64) Color {
	l := 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
	l *= f
	if l < 0 {
		l = 0
	}
	if l > 255 {
		l = 255
	}
	g := uint8(l)
	return Color{R: g, G: g, B: g, A: c.A}
}

// Muted is the generalized faded-card treatment (round 8's grayed-out
// hero, applied to content surfaces and content text): c is pulled
// toward a desaturated, dimmer version of itself — mid-gray quiet, not
// a color change. The result stays well above the DESIGN 3 m floors
// (luminance ~0.6 of the original) while the header keeps the stage.
func Muted(c Color) Color {
	return Lerp(c, SatDim(c, 0.62), 0.34)
}

// ParseHex parses "#RRGGBB" or "#RRGGBBAA" (leading '#' optional).
func ParseHex(s string) (Color, error) {
	h := strings.TrimPrefix(strings.TrimSpace(s), "#")
	if len(h) != 6 && len(h) != 8 {
		return Color{}, errors.New("want #RRGGBB or #RRGGBBAA, got " + strconv.Quote(s))
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return Color{}, errors.New("invalid hex digits in " + strconv.Quote(s))
	}
	if len(h) == 6 {
		return Color{uint8(v >> 16), uint8(v >> 8), uint8(v), 0xff}, nil
	}
	return Color{uint8(v >> 24), uint8(v >> 16), uint8(v >> 8), uint8(v)}, nil
}

// Rect is an integer pixel rectangle. W or H <= 0 means empty.
type Rect struct{ X, Y, W, H int }

// Empty reports whether the rectangle covers no pixels.
func (r Rect) Empty() bool { return r.W <= 0 || r.H <= 0 }

// Inset returns r shrunk by n px on every side (clamped to empty).
func (r Rect) Inset(n int) Rect {
	w, h := r.W-2*n, r.H-2*n
	if w <= 0 || h <= 0 {
		return Rect{}
	}
	return Rect{X: r.X + n, Y: r.Y + n, W: w, H: h}
}

// Intersect returns the overlap of r and o (possibly empty).
func (r Rect) Intersect(o Rect) Rect {
	x0, y0 := r.X, r.Y
	if o.X > x0 {
		x0 = o.X
	}
	y1 := r.Y + r.H
	if o.Y+o.H < y1 {
		y1 = o.Y + o.H
	}
	x1 := r.X + r.W
	if o.X+o.W < x1 {
		x1 = o.X + o.W
	}
	y0n := y0
	if o.Y > y0n {
		y0n = o.Y
	}
	w, h := x1-x0, y1-y0n
	if w <= 0 || h <= 0 {
		return Rect{}
	}
	return Rect{x0, y0n, w, h}
}
