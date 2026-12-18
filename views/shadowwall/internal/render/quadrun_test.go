package render

import "testing"

// The GPU canvas's glyph batching, without a GL context: one draw per run of
// same-atlas, same-color glyphs in call order; an atlas or color change, any
// other primitive and the frame's end close the run first.
func TestQuadRunBatchesGlyphsInCallOrder(t *testing.T) {
	t.Parallel()
	type drawn struct {
		k     quadKey
		quads int
		x     float32 // the run's first vertex: which quad opened it
	}
	var got []drawn
	var first []quadVert
	r := quadRun{draw: func(k quadKey, v []quadVert) {
		if first == nil {
			first = append([]quadVert(nil), v[:6]...)
		}
		got = append(got, drawn{k, len(v) / 6, v[0].x})
	}}
	white, red := Color{255, 255, 255, 255}, Color{255, 0, 0, 255}
	a1w := quadKey{mode: glModeGlyph, tex: 1, col: white}
	a2w := quadKey{mode: glModeGlyph, tex: 2, col: white}
	a2r := quadKey{mode: glModeGlyph, tex: 2, col: red}
	flat := quadKey{mode: glModeFlat, col: red}
	at := func(k quadKey, x float32) { r.push(k, x, 10, x+1, 20, 0.25, 0.5, 0.75, 1) }

	at(a1w, 0)
	at(a1w, 1)
	at(a1w, 2) // the next string, same atlas and color: same run
	at(a2w, 3) // atlas change
	at(a2r, 4) // color change
	at(flat, 5)
	at(flat, 6) // flat quads keep their place, one draw each
	at(a2r, 7)
	if len(got) != 5 {
		t.Fatalf("a glyph run drew before its end: %+v", got)
	}
	r.flush() // the frame's end
	r.flush() // nothing pending: no draw

	want := []drawn{{a1w, 3, 0}, {a2w, 1, 3}, {a2r, 1, 4}, {flat, 1, 5}, {flat, 1, 6}, {a2r, 1, 7}}
	if len(got) != len(want) {
		t.Fatalf("draws = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("draw %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// The strip's two triangles in its own vertex order (0,1,2 then 2,1,3).
	strip := []quadVert{{0, 10, 0.25, 0.5}, {1, 10, 0.75, 0.5}, {0, 20, 0.25, 1},
		{0, 20, 0.25, 1}, {1, 10, 0.75, 0.5}, {1, 20, 0.75, 1}}
	for i := range strip {
		if first[i] != strip[i] {
			t.Fatalf("vertex %d = %+v, want %+v", i, first[i], strip[i])
		}
	}
}

// The stream buffer grows to the longest run and settles: a steady frame
// allocates nothing (PLAN.md budget: 0 steady-state allocs per frame).
func TestQuadRunSteadyFrameAllocsZero(t *testing.T) {
	r := quadRun{draw: func(quadKey, []quadVert) {}}
	glyph := quadKey{mode: glModeGlyph, tex: 1, col: Color{255, 255, 255, 255}}
	frame := func() {
		for i := range 200 {
			r.push(glyph, float32(i), 0, float32(i+1), 1, 0, 0, 1, 1)
		}
		r.push(quadKey{mode: glModeFlat}, 0, 0, 1, 1, 0, 0, 1, 1)
		r.flush()
	}
	if allocs := testing.AllocsPerRun(100, frame); allocs != 0 {
		t.Fatalf("steady frame allocates %.1f times, want 0", allocs)
	}
}
