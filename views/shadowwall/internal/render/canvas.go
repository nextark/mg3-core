package render

// Sprite is a CPU-side RGBA image (straight alpha), row-major, len = W*H*4.
// Backends that draw on the GPU upload it as a texture on first use.
// Opaque marks alpha-255 sprites so blits can take a row-copy fast path.
type Sprite struct {
	W, H   int
	Pix    []byte
	Opaque bool
}

// Canvas is the drawing surface handed out by a Backend for one frame.
// All primitives are alpha-blended (src-over) and clipped to the canvas.
//
// DrawText takes the atlas for one rasterized size; x,y is the top-left of
// the line box (the baseline sits at y+atlas.Ascent). It returns the pen
// advance in pixels.
//
// Push/Pop offset and fade a drawing group (page slide + fade composition);
// state nests two deep and is allocation-free.
type Canvas interface {
	Width() int
	Height() int
	Clear(c Color)
	FillRect(r Rect, c Color)
	// FillGradient fills r with a vertical linear gradient from top to bottom.
	FillGradient(r Rect, top, bottom Color)
	// BlitSprite draws s scaled (nearest-neighbor) into dst; alpha multiplies
	// the source coverage in [0,1].
	BlitSprite(s *Sprite, dst Rect, alpha float64)
	// BlitSpriteTint draws s scaled into dst multiplying by tint (normal
	// blending) — colored soft shapes from white sprites.
	BlitSpriteTint(s *Sprite, dst Rect, alpha float64, tint Color)
	// BlitSpriteAdd draws s scaled into dst additively, tinted — glow
	// halos, bloom passes, LED auras (DESIGN §0 glow discipline).
	BlitSpriteAdd(s *Sprite, dst Rect, alpha float64, tint Color)
	// Flame adds the living flame field (FlameAt) to r at clock t: tongues of the
	// palette's tips over a body of its deep tones rising from r's bottom edge, at
	// strength in [0,1]. The GPU computes it per pixel in the shader; the software
	// canvas on a coarse grid.
	Flame(r Rect, t, strength float64, p FlamePalette)
	// Multiply multiplies everything already drawn under r by m, channel by channel:
	// the night light's tint (Kelvin), applied last in the frame.
	Multiply(r Rect, m Color)
	DrawText(atlas *Atlas, s string, x, y int, c Color) int
	DrawTextBytes(atlas *Atlas, s []byte, x, y int, c Color) int
	// DrawGlyph draws one rune — the zero-alloc path for letter-spaced
	// labels and other per-glyph composition.
	DrawGlyph(atlas *Atlas, r rune, x, y int, c Color) int
	// Push shifts subsequent drawing by (dx,dy) and multiplies its alpha
	// by alpha in [0,1]; Pop restores the previous state. The clip rect
	// nests with the stack.
	Push(dx, dy int, alpha float64)
	Pop()
	// Clip intersects the current draw state with r — nothing drawn after
	// it escapes r (the pane-rect guarantee).
	Clip(r Rect)
}
