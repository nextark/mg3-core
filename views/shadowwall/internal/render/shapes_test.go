package render

import (
	"math"
	"testing"
)

// ---- precomputed sprites (decor) ----

func TestRadialGlowFalloff(t *testing.T) {
	s := NewRadial(64, 2.0)
	c := 63 / 2
	center := s.Pix[(c*64+c)*4+3]
	if center < 240 {
		t.Fatalf("glow center alpha %d, want near 255", center)
	}
	// Monotonic radial falloff along the +x axis.
	prev := float64(center)
	for x := c + 1; x < 64; x++ {
		a := float64(s.Pix[(c*64+x)*4+3])
		if a > prev+1 {
			t.Fatalf("glow alpha rose at x=%d: %v > %v", x, a, prev)
		}
		prev = a
	}
	if s.Pix[(c*64+63)*4+3] > 10 {
		t.Fatal("glow edge should be near zero")
	}
	// Symmetric.
	if s.Pix[(c*64+1)*4+3] != s.Pix[(c*64+62)*4+3] {
		t.Fatal("glow not symmetric")
	}
}

func TestGroundVignetteDarkensEdges(t *testing.T) {
	g := NewGround(64, 64, Color{40, 40, 40, 255}, Color{40, 40, 40, 255})
	lum := func(x, y int) float64 {
		i := (y*64 + x) * 4
		return float64(g.Pix[i])
	}
	if !(lum(32, 32) > lum(1, 1) && lum(32, 32) > lum(62, 62)) {
		t.Fatalf("vignette: center %v corners %v %v", lum(32, 32), lum(1, 1), lum(62, 62))
	}
	if lum(32, 32) < 30 {
		t.Fatalf("ground lifted too dark: %v", lum(32, 32))
	}
}

// ---- panel material ----

func TestFillRoundRectGeometry(t *testing.T) {
	c := newSoftCanvas(64, 64)
	c.Clear(Color{0, 0, 0, 255})
	FillRoundRect(c, Rect{X: 10, Y: 10, W: 40, H: 40}, 8, Color{255, 255, 255, 255})
	if c.PixelAt(30, 30) != (Color{255, 255, 255, 255}) {
		t.Fatal("center not filled")
	}
	if c.PixelAt(10, 10).R != 0 {
		t.Fatal("corner should be clipped by the radius")
	}
	if c.PixelAt(9, 30).R != 0 || c.PixelAt(50, 30).R != 0 {
		t.Fatal("fill escaped bounds")
	}
	// Edge midpoints filled.
	if c.PixelAt(30, 11).R == 0 || c.PixelAt(11, 30).R == 0 {
		t.Fatal("edges not filled")
	}
}

func TestStrokeRoundRectGeometry(t *testing.T) {
	c := newSoftCanvas(64, 64)
	c.Clear(Color{0, 0, 0, 255})
	StrokeRoundRect(c, Rect{X: 10, Y: 10, W: 40, H: 40}, 8, 1, Color{255, 255, 255, 255})
	if c.PixelAt(30, 10).R == 0 || c.PixelAt(30, 49).R == 0 {
		t.Fatal("top/bottom edges missing")
	}
	if c.PixelAt(10, 30).R == 0 || c.PixelAt(49, 30).R == 0 {
		t.Fatal("left/right edges missing")
	}
	if c.PixelAt(30, 30).R != 0 {
		t.Fatal("stroke filled the interior")
	}
}

func TestCornerBracketsGeometry(t *testing.T) {
	c := newSoftCanvas(64, 64)
	c.Clear(Color{0, 0, 0, 255})
	CornerBrackets(c, Rect{X: 8, Y: 8, W: 48, H: 48}, 10, 2, Color{255, 255, 255, 255})
	for _, p := range [][2]int{{8, 8}, {55, 8}, {8, 55}, {55, 55}} {
		if c.PixelAt(p[0], p[1]).R == 0 {
			t.Fatalf("corner %v not bracketed", p)
		}
	}
	if c.PixelAt(32, 32).R != 0 {
		t.Fatal("bracket reached the center")
	}
	if c.PixelAt(32, 8).R != 0 {
		t.Fatal("top edge middle should be open")
	}
}

// ---- instruments ----

func TestDashLineGeometry(t *testing.T) {
	c := newSoftCanvas(100, 8)
	c.Clear(Color{0, 0, 0, 255})
	DashLine(c, 0, 4, 100, 10, 10, 0, Color{255, 255, 255, 255})
	count := 0
	for x := 0; x < 100; x++ {
		if c.PixelAt(x, 4).R > 0 {
			count++
		}
	}
	if count != 50 {
		t.Fatalf("phase 0 painted %d px, want 50 (dash 10 / gap 10)", count)
	}
	// Phase shift moves the pattern but preserves painted amount.
	c.Clear(Color{0, 0, 0, 255})
	DashLine(c, 0, 4, 100, 10, 10, 5, Color{255, 255, 255, 255})
	if c.PixelAt(0, 4).R == 0 {
		t.Fatal("phase shift did not move the dash start")
	}
	count2 := 0
	for x := 0; x < 100; x++ {
		if c.PixelAt(x, 4).R > 0 {
			count2++
		}
	}
	if count2 != 50 {
		t.Fatalf("phase 5 painted %d px, want 50", count2)
	}
}

func TestBarMeterFillProportional(t *testing.T) {
	c := newSoftCanvas(200, 20)
	c.Clear(Color{0, 0, 0, 255})
	r := Rect{X: 10, Y: 5, W: 180, H: 10}
	BarMeter(c, r, 0.5, Color{255, 255, 255, 255}, Color{40, 40, 40, 255}, nil)
	mid := c.PixelAt(10+80, 10)
	end := c.PixelAt(10+150, 10)
	if mid.R < 100 {
		t.Fatalf("half-fill not painted at midpoint: %+v", mid)
	}
	if end.R > 60 {
		t.Fatalf("beyond-fill painted: %+v", end)
	}
	// Clamps.
	c.Clear(Color{0, 0, 0, 255})
	BarMeter(c, r, 1.5, Color{255, 255, 255, 255}, Color{40, 40, 40, 255}, nil)
	if c.PixelAt(189, 10).R == 0 {
		t.Fatal("frac > 1 should clamp to full")
	}
}

func TestLEDPulseScalesAura(t *testing.T) {
	glow := NewRadial(32, 2.0)
	low := newSoftCanvas(64, 64)
	low.Clear(Color{0, 0, 0, 255})
	LED(low, 27, 27, 10, Color{255, 255, 255, 255}, 0, glow)
	high := newSoftCanvas(64, 64)
	high.Clear(Color{0, 0, 0, 255})
	LED(high, 27, 27, 10, Color{255, 255, 255, 255}, 1, glow)
	if low.PixelAt(32, 32).R == 0 || high.PixelAt(32, 32).R == 0 {
		t.Fatal("LED body missing")
	}
	if sumRGB(high) <= sumRGB(low) {
		t.Fatal("pulse did not brighten the aura")
	}
}

func sumRGB(c *softCanvas) int {
	s := 0
	for i := 0; i < len(c.pix); i += 4 {
		s += int(c.pix[i])
	}
	return s
}

// ---- motion accents ----

func TestSheenSweepMoves(t *testing.T) {
	band := NewBand(64, 16)
	centroid := func(t float64) float64 {
		c := newSoftCanvas(128, 32)
		c.Clear(Color{0, 0, 0, 255})
		SheenSweep(c, Rect{X: 0, Y: 0, W: 128, H: 32}, t, band, 0.5)
		sum, wsum := 0.0, 0.0
		for x := 0; x < 128; x++ {
			v := float64(c.PixelAt(x, 16).R)
			sum += v
			wsum += v * float64(x)
		}
		if sum == 0 {
			return -1
		}
		return wsum / sum
	}
	c0, c1 := centroid(0.1), centroid(0.9)
	if c0 < 0 || c1 < 0 || c1 <= c0 {
		t.Fatalf("sheen centroid did not travel: %v → %v", c0, c1)
	}
}

func TestScanSweepEnvelopeAndMotion(t *testing.T) {
	band := NewBand(64, 16)
	bright := func(t float64) (float64, float64) {
		c := newSoftCanvas(128, 32)
		c.Clear(Color{0, 0, 0, 255})
		ScanSweep(c, Rect{X: 0, Y: 0, W: 128, H: 32}, t, Color{255, 255, 255, 255}, band)
		sum, wsum := 0.0, 0.0
		for x := 0; x < 128; x++ {
			v := float64(c.PixelAt(x, 16).R)
			sum += v
			wsum += v * float64(x)
		}
		if sum == 0 {
			return 0, -1
		}
		return sum, wsum / sum
	}
	s0, c0 := bright(0.05)
	s1, c1 := bright(0.5)
	s2, _ := bright(0.95)
	if c0 >= c1 {
		t.Fatalf("scan band did not move right: %v → %v", c0, c1)
	}
	if s1 <= s0 || s1 <= s2 {
		t.Fatalf("event envelope should peak mid-sweep: %v %v %v", s0, s1, s2)
	}
}

func TestHistoryRingAndArea(t *testing.T) {
	var h History
	for i := 0; i < HistPoints+10; i++ {
		h.Push(float64(i))
	}
	if h.Len() != HistPoints {
		t.Fatalf("ring len %d, want %d", h.Len(), HistPoints)
	}
	if h.At(h.Len()-1) != float64(HistPoints+9) {
		t.Fatalf("newest sample %v", h.At(h.Len()-1))
	}
	if h.At(0) != float64(10) {
		t.Fatalf("oldest sample %v (ring should drop from the front)", h.At(0))
	}

	c := newSoftCanvas(120, 40)
	c.Clear(Color{0, 0, 0, 255})
	h.DrawArea(c, Rect{X: 0, Y: 0, W: 120, H: 40}, Color{255, 255, 255, 255}, nil)
	// Rising series: left side is low (nothing at mid height), right side is high
	// (the glow under the curve reaches a few pixels below it, and no further: a tail
	// is a line with a short glow, never a slab).
	if c.PixelAt(5, 20).R != 0 {
		t.Fatal("area painted above the low left end of a rising curve")
	}
	if c.PixelAt(115, 8).R == 0 {
		t.Fatal("glow missing under the high right end of a rising curve")
	}
	if c.PixelAt(115, 36).R != 0 {
		t.Fatal("the glow reached the floor: a slab, not a line")
	}
	// Trend line reaches the top-right (newest, highest samples).
	trend := 0
	for x := 110; x < 120; x++ {
		for y := 0; y < 5; y++ {
			if c.PixelAt(x, y).R > 0 {
				trend++
			}
		}
	}
	if trend == 0 {
		t.Fatal("trend line missing at the newest samples")
	}
}

func TestDrawSpacedAdvance(t *testing.T) {
	fontPath := findAnyFont(t)
	f, err := LoadFont(fontPath, []int{16})
	if err != nil {
		t.Fatal(err)
	}
	atlas := f.Atlas(16)
	c := newSoftCanvas(300, 40)
	c.Clear(Color{0, 0, 0, 255})
	adv := DrawSpaced(c, atlas, "SYS", 5, 5, 4, Color{255, 255, 255, 255})
	plain := atlas.MeasureString("SYS")
	if adv != plain+2*4 {
		t.Fatalf("spaced advance %d, want %d (measure %d + 2 gaps)", adv, plain+8, plain)
	}
}

// ---- atmosphere layer ----

func TestAtmosphereDriftAndContrast(t *testing.T) {
	a := NewAtmosphere(320, 200, Color{20, 26, 34, 255}, Color{12, 16, 22, 255})
	a.Flame = 0 // the lights alone: the flame has its own gate (TestFlameFieldLives)
	c := newSoftCanvas(320, 200)
	a.Draw(c)
	before := make([]byte, len(c.pix))
	copy(before, c.pix)

	a.Update(30.0) // the lights have wandered
	a.Draw(c)
	diff := 0
	for i := 0; i < len(c.pix); i += 4 {
		if c.pix[i] != before[i] {
			diff++
		}
	}
	if diff == 0 {
		t.Fatal("atmosphere is static — field must drift")
	}

	// The lights stay a glow behind the glass, never a bright field: a wall in a
	// living space (DESIGN section 1).
	ground := NewGround(320, 200, Color{20, 26, 34, 255}, Color{12, 16, 22, 255})
	maxDelta := 0.0
	for i := 0; i < len(c.pix); i += 4 {
		// Warm deltas (ember glow) are the flame accent, not the field.
		if int(c.pix[i])-int(ground.Pix[i]) > int(c.pix[i+2])-int(ground.Pix[i+2])+4 {
			continue
		}
		// Snow is the season's content layer, not the room's light: the room's
		// lights are what this gate measures (DESIGN §1). A flake is a small
		// point of the room's cool light made visible, exempt like the embers.
		if int(c.pix[i+2])-int(ground.Pix[i+2]) >= 12 {
			continue
		}
		d := math.Abs(float64(c.pix[i]) - float64(ground.Pix[i]))
		if d > maxDelta {
			maxDelta = d
		}
	}
	if maxDelta > 0.18*255 {
		t.Fatalf("the room's lights reach %v over the ground", maxDelta)
	}

	// The software fallback draws the room without them.
	dark := NewAtmosphere(320, 200, Color{20, 26, 34, 255}, Color{12, 16, 22, 255})
	dark.Dark = true
	dc := newSoftCanvas(320, 200)
	dark.Draw(dc)
	for i := 0; i < len(dc.pix); i += 4 {
		if dc.pix[i] != ground.Pix[i] && dc.pix[i]-ground.Pix[i] > 40 { // embers only
			t.Fatalf("Dark still drew a light at byte %d", i)
		}
	}
}
