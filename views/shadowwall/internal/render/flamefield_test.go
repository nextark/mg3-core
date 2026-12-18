package render

import (
	"math"
	"testing"
)

// The living flame rises from the foot of its rect, moves from frame to frame, and
// stays a field of light behind the glass, never a bright wall: its mean over the room
// is low and even its core is soft.
func TestFlameFieldLives(t *testing.T) {
	t.Parallel()
	p := FlamePalette{Body: Color{R: 20, G: 32, B: 98, A: 255}, Body2: Color{R: 36, G: 24, B: 107, A: 255},
		Tip: Color{R: 125, G: 240, B: 217, A: 255}, Tip2: Color{R: 115, G: 168, B: 215, A: 255}}
	frame := func(at float64) *softCanvas {
		c := newSoftCanvas(320, 200)
		c.Clear(Color{A: 255})
		c.Flame(Rect{X: 0, Y: 0, W: 320, H: 200}, at, flameBase, p)
		return c
	}
	lum := func(c *softCanvas, y0, y1 int) float64 {
		sum := 0.0
		for y := y0; y < y1; y++ {
			for x := 0; x < c.w; x++ {
				i := (y*c.w + x) * 4
				sum += 0.3*float64(c.pix[i]) + 0.59*float64(c.pix[i+1]) + 0.11*float64(c.pix[i+2])
			}
		}
		return sum / float64((y1-y0)*c.w)
	}
	a := frame(3)
	foot, top := lum(a, 150, 200), lum(a, 0, 50)
	if foot < 4*top || foot < 8 {
		t.Fatalf("the flame should stand at the foot and thin upward: foot %.1f, top %.1f", foot, top)
	}
	if mean := lum(a, 0, 200); mean > 0.12*255 {
		t.Fatalf("the flame is a field behind the glass, not a bright wall: mean %.1f", mean)
	}
	// At its brightest (the swell's top, an episode's peak) its mean over the room's
	// middle band stays under what the glass surface adds over the ground, so the gaps
	// between the cards never out-shine the cards (hierarchy_test.go).
	full := newSoftCanvas(320, 200)
	full.Clear(Color{A: 255})
	full.Flame(Rect{X: 0, Y: 0, W: 320, H: 200}, 3, flameBase*(1+flameFlare), p)
	if band := lum(full, 25, 166); band > 12 {
		t.Fatalf("the flame at full lifts the room's middle band by %.1f, over the glass budget", band)
	} else {
		t.Logf("flame at full: middle band +%.1f luminance", band)
	}
	peak := 0.0
	for i := 0; i < len(a.pix); i += 4 {
		peak = math.Max(peak, float64(a.pix[i+2]))
	}
	if peak > 0.75*255 {
		t.Fatalf("even the flame's core is soft: peak blue %.0f", peak)
	}
	b := frame(4)
	moved := 0
	for i := 0; i < len(a.pix); i += 4 {
		if a.pix[i+2] != b.pix[i+2] {
			moved++
		}
	}
	if moved < len(a.pix)/4/10 {
		t.Fatalf("the flame must move: %d of %d pixels changed in a second", moved, len(a.pix)/4)
	}
	// The field is the same function the shader draws: in [0,1], nothing above the top,
	// and the shade and the shimmer vary across the room and move.
	for _, v := range []float64{0, 0.5, 1} {
		if f, shade, glow := FlameAt(0.3, v, 1.6, 3); f < 0 || f > 1 || shade < 0 || shade > 1 || glow < 0 || glow > 1 {
			t.Fatalf("FlameAt(0.3, %v) = %v %v %v, outside [0,1]", v, f, shade, glow)
		}
	}
	if f, _, _ := FlameAt(0.5, 0.02, 1.6, 3); f > 0.05 {
		t.Fatalf("the flame reaches the top of the room: %v at v=0.02", f)
	}
	_, shadeL, glowL := FlameAt(0.1, 0.8, 1.6, 3)
	_, shadeR, glowR := FlameAt(0.9, 0.8, 1.6, 3)
	_, _, glowLater := FlameAt(0.1, 0.8, 1.6, 3+shimmerPeriod/2)
	if shadeL == shadeR || glowL == glowR {
		t.Fatalf("the shade and the shimmer should vary across the room: %v/%v, %v/%v", shadeL, shadeR, glowL, glowR)
	}
	if math.Abs(glowLater-glowL) < 0.5 {
		t.Fatalf("half a period later the shimmer band should have moved off: %v then %v", glowL, glowLater)
	}
}

// The flame breathes: its strength swells and falls on a slow period and never leaves
// the band the rest strength and the flare allow.
func TestFlameBreathes(t *testing.T) {
	t.Parallel()
	a := NewAtmosphere(64, 40, Color{20, 26, 34, 255}, Color{12, 16, 22, 255})
	lo, hi := math.Inf(1), 0.0
	for i := 0; i < 200; i++ {
		a.Update(flameBreath / 100)
		k := a.FlameStrength()
		lo, hi = math.Min(lo, k), math.Max(hi, k)
	}
	if hi-lo < flameBase*flameSwell*0.9 || lo < flameBase*(1-flameSwell)*0.99 || hi > flameBase*(1+flameFlare)*1.01 {
		t.Fatalf("breath ran %.3f..%.3f for rest %.2f, swell %.2f, flare %.2f", lo, hi, flameBase, flameSwell, flameFlare)
	}
}
