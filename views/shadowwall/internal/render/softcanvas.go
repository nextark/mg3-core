package render

// softCanvas is the pure-Go RGBA rasterizer shared by the memory and
// software (fbdev) backends. Pixel format: straight-alpha RGBA8, row-major.

// stackDepth is what the scene nests: the frame's base, a page group, the per-pane
// scope, and one group inside a pane. A deeper Push keeps the stack balanced but its
// state is lost; InkTracker fails the integrity scan on it.
const stackDepth = 6

// drawState is one Push level: offset, alpha multiplier and clip rect.
type drawState struct {
	dx, dy int
	alpha  float64
	clip   Rect
}

type softCanvas struct {
	w, h  int
	pix   []byte
	stk   [stackDepth]drawState // allocation-free nesting
	over  int                   // Push calls past the stack's depth, still owed a Pop
	sp    int
	fgrid []float32 // the flame field's samples (Flame), kept across frames
}

func newSoftCanvas(w, h int) *softCanvas {
	c := &softCanvas{w: w, h: h, pix: make([]byte, w*h*4)}
	c.stk[0] = drawState{alpha: 1, clip: Rect{0, 0, w, h}}
	return c
}

func (c *softCanvas) Width() int  { return c.w }
func (c *softCanvas) Height() int { return c.h }

func (c *softCanvas) Push(dx, dy int, alpha float64) {
	if c.sp+1 >= len(c.stk) {
		c.over++
		return
	}
	prev := c.stk[c.sp]
	c.sp++
	if alpha < 0 {
		alpha = 0
	}
	if alpha > 1 {
		alpha = 1
	}
	c.stk[c.sp] = drawState{dx: prev.dx + dx, dy: prev.dy + dy,
		alpha: prev.alpha * alpha, clip: prev.clip}
}

// Clip intersects the current state's clip with r (all primitives clip
// against it — nothing escapes its pane rect).
func (c *softCanvas) Clip(r Rect) {
	r.X += c.stk[c.sp].dx
	r.Y += c.stk[c.sp].dy
	c.stk[c.sp].clip = c.stk[c.sp].clip.Intersect(r)
}

func (c *softCanvas) Pop() {
	if c.over > 0 {
		c.over--
		return
	}
	if c.sp > 0 {
		c.sp--
	}
}

func (c *softCanvas) st() drawState { return c.stk[c.sp] }

// scaled returns col with alpha multiplied by the state alpha.
func (st drawState) scaled(col Color) Color {
	if st.alpha >= 1 {
		return col
	}
	return Color{col.R, col.G, col.B, uint8(float64(col.A) * st.alpha)}
}

// PixelAt returns the straight-alpha color at x,y (bounds-checked).
func (c *softCanvas) PixelAt(x, y int) Color {
	if x < 0 || y < 0 || x >= c.w || y >= c.h {
		return Color{}
	}
	i := (y*c.w + x) * 4
	return Color{c.pix[i], c.pix[i+1], c.pix[i+2], c.pix[i+3]}
}

func (c *softCanvas) Clear(col Color) {
	for i := 0; i < len(c.pix); i += 4 {
		c.pix[i] = col.R
		c.pix[i+1] = col.G
		c.pix[i+2] = col.B
		c.pix[i+3] = col.A
	}
}

// blendPx writes src over the straight-alpha pixel at index i.
func blendPx(pix []byte, i int, r, g, b, a uint8) {
	switch a {
	case 0:
		return
	case 255:
		pix[i], pix[i+1], pix[i+2], pix[i+3] = r, g, b, 255
		return
	}
	sa := float64(a) / 255
	da := float64(pix[i+3]) / 255
	oa := sa + da*(1-sa)
	if oa <= 0 {
		pix[i], pix[i+1], pix[i+2], pix[i+3] = 0, 0, 0, 0
		return
	}
	ws, wd := sa/oa, (da*(1-sa))/oa
	pix[i] = uint8(float64(r)*ws + float64(pix[i])*wd)
	pix[i+1] = uint8(float64(g)*ws + float64(pix[i+1])*wd)
	pix[i+2] = uint8(float64(b)*ws + float64(pix[i+2])*wd)
	pix[i+3] = uint8(oa * 255)
}

func (c *softCanvas) FillRect(r Rect, col Color) {
	st := c.st()
	r.X += st.dx
	r.Y += st.dy
	r = r.Intersect(c.stk[c.sp].clip)
	col = st.scaled(col)
	for y := r.Y; y < r.Y+r.H; y++ {
		row := y * c.w * 4
		for x := r.X; x < r.X+r.W; x++ {
			blendPx(c.pix, row+x*4, col.R, col.G, col.B, col.A)
		}
	}
}

func (c *softCanvas) FillGradient(r Rect, top, bottom Color) {
	st := c.st()
	r.X += st.dx
	r.Y += st.dy
	r = r.Intersect(c.stk[c.sp].clip)
	if r.Empty() {
		return
	}
	top = st.scaled(top)
	bottom = st.scaled(bottom)
	for y := 0; y < r.H; y++ {
		t := 0.0
		if r.H > 1 {
			t = float64(y) / float64(r.H-1)
		}
		row := Lerp(top, bottom, t)
		off := (r.Y+y)*c.w*4 + r.X*4
		for x := 0; x < r.W; x++ {
			blendPx(c.pix, off+x*4, row.R, row.G, row.B, row.A)
		}
	}
}

func (c *softCanvas) BlitSprite(s *Sprite, dst Rect, alpha float64) {
	c.blitTinted(s, dst, alpha, Color{255, 255, 255, 255}, false)
}

func (c *softCanvas) BlitSpriteTint(s *Sprite, dst Rect, alpha float64, tint Color) {
	c.blitTinted(s, dst, alpha, tint, false)
}

func (c *softCanvas) BlitSpriteAdd(s *Sprite, dst Rect, alpha float64, tint Color) {
	c.blitTinted(s, dst, alpha, tint, true)
}

// blitTinted scales s into dst with bilinear sampling (soft sprites must
// scale smoothly), tinting rgb and blending src-over or additive.
func (c *softCanvas) blitTinted(s *Sprite, dst Rect, alpha float64, tint Color, additive bool) {
	if s == nil || s.W <= 0 || s.H <= 0 || len(s.Pix) < s.W*s.H*4 {
		return
	}
	st := c.st()
	dst.X += st.dx
	dst.Y += st.dy
	dst = dst.Intersect(c.stk[c.sp].clip)
	if dst.Empty() {
		return
	}
	alpha *= st.alpha
	if alpha <= 0 {
		return
	}
	if alpha > 1 {
		alpha = 1
	}

	// Opaque 1:1 blit fast path (the baked atmosphere ground).
	if s.Opaque && alpha >= 1 && !additive && tint == (Color{255, 255, 255, 255}) &&
		dst.W == s.W && dst.H == s.H {
		for y := 0; y < dst.H; y++ {
			so := y * s.W * 4
			do := (dst.Y+y)*c.w*4 + dst.X*4
			copy(c.pix[do:do+dst.W*4], s.Pix[so:so+dst.W*4])
		}
		return
	}

	tr, tg, tb := float64(tint.R)/255, float64(tint.G)/255, float64(tint.B)/255
	for y := 0; y < dst.H; y++ {
		// Bilinear sample row (smooth scaling for glows/bands).
		sy := (float64(y)+0.5)*float64(s.H)/float64(dst.H) - 0.5
		y0 := int(sy)
		fy := sy - float64(y0)
		if y0 < 0 {
			y0, fy = 0, 0
		}
		y1 := y0 + 1
		if y1 >= s.H {
			y1 = s.H - 1
		}
		for x := 0; x < dst.W; x++ {
			sx := (float64(x)+0.5)*float64(s.W)/float64(dst.W) - 0.5
			x0 := int(sx)
			fx := sx - float64(x0)
			if x0 < 0 {
				x0, fx = 0, 0
			}
			x1 := x0 + 1
			if x1 >= s.W {
				x1 = s.W - 1
			}
			i00 := (y0*s.W + x0) * 4
			i01 := (y0*s.W + x1) * 4
			i10 := (y1*s.W + x0) * 4
			i11 := (y1*s.W + x1) * 4
			a := float64(s.Pix[i00+3])*(1-fx)*(1-fy) +
				float64(s.Pix[i01+3])*fx*(1-fy) +
				float64(s.Pix[i10+3])*(1-fx)*fy +
				float64(s.Pix[i11+3])*fx*fy
			rr := float64(s.Pix[i00])*(1-fx)*(1-fy) +
				float64(s.Pix[i01])*fx*(1-fy) +
				float64(s.Pix[i10])*(1-fx)*fy +
				float64(s.Pix[i11])*fx*fy
			gg := float64(s.Pix[i00+1])*(1-fx)*(1-fy) +
				float64(s.Pix[i01+1])*fx*(1-fy) +
				float64(s.Pix[i10+1])*(1-fx)*fy +
				float64(s.Pix[i11+1])*fx*fy
			bb := float64(s.Pix[i00+2])*(1-fx)*(1-fy) +
				float64(s.Pix[i01+2])*fx*(1-fy) +
				float64(s.Pix[i10+2])*(1-fx)*fy +
				float64(s.Pix[i11+2])*fx*fy
			a *= alpha / 255
			if a <= 0 {
				continue
			}
			di := (dst.Y+y)*c.w*4 + (dst.X+x)*4
			if additive {
				c.pix[di] = clampByte(float64(c.pix[di]) + rr*tr*a)
				c.pix[di+1] = clampByte(float64(c.pix[di+1]) + gg*tg*a)
				c.pix[di+2] = clampByte(float64(c.pix[di+2]) + bb*tb*a)
				c.pix[di+3] = 255
				continue
			}
			blendPx(c.pix, di,
				clampByte(rr*tr), clampByte(gg*tg), clampByte(bb*tb),
				uint8(a*255))
		}
	}
}

func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func (c *softCanvas) DrawText(atlas *Atlas, s string, x, y int, col Color) int {
	if atlas == nil || col.A == 0 {
		return 0
	}
	st := c.st()
	col = st.scaled(col)
	if col.A == 0 {
		return 0
	}
	x += st.dx
	y += st.dy
	pen := x
	base := y + atlas.Ascent
	for len(s) > 0 {
		r, n := decodeRuneString(s)
		s = s[n:]
		pen += c.blitGlyph(atlas, r, pen, base, col)
	}
	return pen - x
}

func (c *softCanvas) DrawTextBytes(atlas *Atlas, s []byte, x, y int, col Color) int {
	if atlas == nil || col.A == 0 {
		return 0
	}
	st := c.st()
	col = st.scaled(col)
	if col.A == 0 {
		return 0
	}
	x += st.dx
	y += st.dy
	pen := x
	base := y + atlas.Ascent
	for len(s) > 0 {
		r, n := decodeRune(s)
		s = s[n:]
		pen += c.blitGlyph(atlas, r, pen, base, col)
	}
	return pen - x
}

// DrawGlyph draws one rune at x,y (top of line box) and returns the
// advance. Zero-alloc building block for spaced labels.
func (c *softCanvas) DrawGlyph(atlas *Atlas, r rune, x, y int, col Color) int {
	if atlas == nil || col.A == 0 {
		return 0
	}
	st := c.st()
	col = st.scaled(col)
	if col.A == 0 {
		return 0
	}
	return c.blitGlyph(atlas, r, x+st.dx, y+st.dy+atlas.Ascent, col)
}

// blitGlyph draws one glyph at pen,base and returns its advance.
func (c *softCanvas) blitGlyph(atlas *Atlas, r rune, pen, base int, col Color) int {
	g, ok := atlas.Glyphs[r]
	if !ok {
		g, ok = atlas.Glyphs['?']
		if !ok {
			return atlas.MissingAdvance
		}
	}
	gx, gy := pen+g.BearingX, base-g.BearingY
	cx := Rect{gx, gy, g.W, g.H}.Intersect(c.stk[c.sp].clip)
	for yy := 0; yy < cx.H; yy++ {
		for xx := 0; xx < cx.W; xx++ {
			// glyph-local pixel → sheet position
			fx, fy := cx.X+xx-gx, cx.Y+yy-gy
			cov := atlas.Pix[(g.Y+fy)*atlas.W+(g.X+fx)]
			if cov == 0 {
				continue
			}
			a := uint8(uint32(cov) * uint32(col.A) / 255)
			di := (cx.Y+yy)*c.w*4 + (cx.X+xx)*4
			blendPx(c.pix, di, col.R, col.G, col.B, a)
		}
	}
	return g.Advance
}
