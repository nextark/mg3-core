package render

import (
	"math"
	"testing"
)

// Flame moments are dt-based (same timeline at any frame rate),
// budgeted (episodic, not permanent) and allocation-free.
func TestFlameMomentsDTBasedAndBudgeted(t *testing.T) {
	step := func(fps int) float64 {
		var f FlameMoments
		dt := 1.0 / float64(fps)
		var last float64
		for i := 0; i < fps*25; i++ { // 25 simulated seconds
			f.Update(dt)
			if f.t > 12.8 && f.t < 12.9 {
				last = f.Strength()
			}
		}
		return last
	}
	s25, s50 := step(25), step(50)
	if math.Abs(s25-s50) > 0.02 {
		t.Fatalf("flame strength differs by frame rate: %v vs %v", s25, s50)
	}

	// Budget: episodes are rare (duty cycle < 30%).
	var f FlameMoments
	active := 0
	for i := 0; i < 2500; i++ {
		f.Update(0.01)
		if f.Active() {
			active++
		}
	}
	if duty := float64(active) / 2500; duty > 0.30 {
		t.Fatalf("flame duty cycle %.2f — moments must stay episodic", duty)
	}

	// Allocations: the draw path stays clean.
	glow := NewRadial(64, 2.0)
	c := newSoftCanvas(200, 80)
	allocs := testing.AllocsPerRun(100, func() {
		f.Update(0.016)
		f.DrawLick(c, Rect{X: 10, Y: 10, W: 180, H: 60}, glow, Color{R: 255, G: 176, B: 74, A: 255}, 1, 0)
	})
	if allocs != 0 {
		t.Fatalf("flame draw allocates: %v per frame", allocs)
	}
}
