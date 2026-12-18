package cmdcore

import (
	"math"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// Flame moments stay a budget: episodic, not permanent — duty < 30% of
// the wall clock, same timeline at any frame rate.
func TestFlameBudget(t *testing.T) {
	step := func(fps int) (float64, float64) {
		var f render.FlameMoments
		dt := 1.0 / float64(fps)
		var duty int
		n := fps * 40
		for i := 0; i < n; i++ {
			f.Update(dt)
			if f.Active() {
				duty++
			}
		}
		return f.Strength(), float64(duty) / float64(n)
	}
	s25, d25 := step(25)
	s50, d50 := step(50)
	if math.Abs(s25-s50) > 0.02 {
		t.Fatalf("flame strength differs by frame rate: %v vs %v", s25, s50)
	}
	if d25 > 0.30 || d50 > 0.30 {
		t.Fatalf("flame duty cycle %.2f/%.2f — moments must stay episodic", d25, d50)
	}
	if d25 == 0 {
		t.Fatal("flame never fires — the budget is a presence, not an absence")
	}
}

// Drift flourishes: occasional, deterministic and drawn from the
// canonical pane/legacy message set only.
func TestFlourishSchedule(t *testing.T) {
	// One recorded message per appearance (a rising edge of Active), so
	// the comparison is per-event, not per-sample.
	step := func(fps int) []string {
		var f Flourish
		dt := 1.0 / float64(fps)
		var msgs []string
		wasActive := false
		for i := 0; i < fps*90; i++ {
			f.Update(dt)
			if f.Active() && !wasActive {
				msgs = append(msgs, f.Message())
			}
			wasActive = f.Active()
		}
		return msgs
	}
	a, b := step(25), step(50)
	if len(a) != len(b) {
		t.Fatalf("flourish count differs by frame rate: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("flourish %d differs by frame rate: %q vs %q", i, a[i], b[i])
		}
	}
	if len(a) == 0 {
		t.Fatal("no flourishes in 90 s — the Drift drift must appear")
	}
	seen := map[string]bool{}
	for _, m := range a {
		seen[m] = true
	}
	for m := range seen {
		ok := false
		for _, cm := range FlourishMessages {
			if cm == m {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("flourish %q is not a canonical message", m)
		}
	}

	// Budget: "occasional, never wallpaper" — duty < 25%.
	var f Flourish
	active, n := 0, 25*90
	for i := 0; i < n; i++ {
		f.Update(1.0 / 25)
		if f.Active() {
			active++
		}
	}
	if duty := float64(active) / float64(n); duty >= 0.25 {
		t.Fatalf("flourish duty %.2f — must stay occasional (< 0.25)", duty)
	}
}
