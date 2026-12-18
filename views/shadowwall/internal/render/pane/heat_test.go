package pane_test

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
)

// A reading heats up through the palette in order and never jumps: cool at the bottom,
// the text in the middle, red past the top, and every step between its neighbours.
func TestHeatRampRunsThroughThePalette(t *testing.T) {
	t.Parallel()
	th := panetest.Theme()
	r := pane.GPUTempRamp(th)
	if got := r.At(20); got != th.Cool {
		t.Errorf("cold reads %v, want cool", got)
	}
	if got := r.At(55); got != th.Text {
		t.Errorf("the middle reads %v, want text", got)
	}
	if got := r.At(120); got != th.Crit {
		t.Errorf("past the top reads %v, want crit", got)
	}
	mid := r.At(75)
	if mid == th.Notable || mid == th.Warn {
		t.Errorf("between amber and coral reads a stop, not a blend: %v", mid)
	}
	load := pane.LoadRamp(th, th.Cool)
	if got := load.At(0.3); got != th.Cool {
		t.Errorf("a low load keeps its tint: %v", got)
	}
	if got := load.At(1); got != th.Crit {
		t.Errorf("a full load reads %v, want crit", got)
	}
}
