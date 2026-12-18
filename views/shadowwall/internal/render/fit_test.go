package render

import "testing"

// TestDrawFitEllipsis: worst-case strings must fit their rect with "…".
func TestDrawFitEllipsis(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{24})
	if err != nil {
		t.Fatal(err)
	}
	a := f.Atlas(24)
	worst := []string{
		"/very/long/path/to/a/deeply/nested/metrics/stream/file.json",
		"reviewer-extremely-long-session-identifier-XVII",
		"123456789012345.67 TOK/S",
		"a/\\:.,-_%",
	}
	for _, s := range worst {
		c := newSoftCanvas(400, 40)
		c.Clear(Color{0, 0, 0, 255})
		adv := DrawFit(c, a, s, 2, 2, 180, Color{255, 255, 255, 255})
		if adv > 180 {
			t.Errorf("%q: advance %d exceeds maxW", s, adv)
		}
		// nothing painted beyond x=2+180
		for y := 0; y < 40; y++ {
			for x := 2 + 181; x < 400; x++ {
				i := (y*400 + x) * 4
				if c.pix[i] != 0 {
					t.Fatalf("%q escaped its fit width at x=%d", s, x)
				}
			}
		}
	}
}

// TestClipContainsDrawing: the canvas clip guarantees nothing escapes a
// pane rect (fitment discipline, backend-level).
func TestClipContainsDrawing(t *testing.T) {
	c := newSoftCanvas(200, 200)
	c.Clear(Color{0, 0, 0, 255})
	c.Push(0, 0, 1)
	c.Clip(Rect{X: 50, Y: 50, W: 60, H: 60})
	c.FillRect(Rect{X: 0, Y: 0, W: 200, H: 200}, Color{255, 255, 255, 255})
	fontPath := findAnyFont(t)
	f, _ := LoadFont(fontPath, []int{24})
	DrawFit(c, f.Atlas(24), "/overlong/string/that/keeps/going/and/going", 0, 0, 500, Color{255, 255, 255, 255})
	c.BlitSprite(D().Glow, Rect{X: 0, Y: 0, W: 300, H: 300}, 1)
	c.Pop()
	for y := 0; y < 200; y++ {
		for x := 0; x < 200; x++ {
			inside := x >= 50 && x < 110 && y >= 50 && y < 110
			i := (y*200 + x) * 4
			if !inside && c.pix[i] != 0 {
				t.Fatalf("drawing escaped clip at (%d,%d)", x, y)
			}
		}
	}
}
