package render

// quadVert is one vertex of the GPU canvas's stream buffer: pixel position and texture uv.
type quadVert struct{ x, y, u, v float32 }

// quadKey is everything one draw call shares: shader mode, texture and the color uniforms.
type quadKey struct {
	mode             int
	tex              uint32
	col, top, bottom Color
}

// quadRun is the GPU canvas's pending draw: quads under one key, two triangles each, drawn in
// one call. A glyph waits for the next glyph of the same atlas and color, so a run of text is
// one draw instead of one per glyph; every other primitive draws at once, closing the run
// first, so the frame keeps its call order. vert is reused: it grows to the longest run and
// settles there.
type quadRun struct {
	key  quadKey
	vert []quadVert
	draw func(quadKey, []quadVert) // one draw call: GL on the GPU canvas, a recorder in tests
}

// push queues one quad as the triangle strip's own two triangles (0,1,2 and 2,1,3), so a
// batched quad rasterizes as the single strip did.
func (r *quadRun) push(k quadKey, x0, y0, x1, y1, u0, v0, u1, v1 float32) {
	if k != r.key {
		r.flush()
		r.key = k
	}
	r.vert = append(r.vert,
		quadVert{x0, y0, u0, v0}, quadVert{x1, y0, u1, v0}, quadVert{x0, y1, u0, v1},
		quadVert{x0, y1, u0, v1}, quadVert{x1, y0, u1, v0}, quadVert{x1, y1, u1, v1})
	if k.mode != glModeGlyph {
		r.flush()
	}
}

// flush draws the pending run, if any. The canvas calls it before any GL state change a
// waiting glyph must not see (clear, blend function) and the backend at the frame's end.
func (r *quadRun) flush() {
	if len(r.vert) == 0 {
		return
	}
	r.draw(r.key, r.vert)
	r.vert = r.vert[:0]
}
