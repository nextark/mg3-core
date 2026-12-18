package chrome

import (
	"math"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
)

// A gauge below ninety holds still; at ninety-five it shakes within tremorPx on two
// frequencies, so it is never a tick and never a jump (operator: "a little bit
// vibrating", DESIGN §4 caps).
func TestGaugeTremorIsSmallAndOnlyNearFull(t *testing.T) {
	t.Parallel()
	sans, mono := panetest.Fonts(t)
	h := NewHeader("header", sans, mono, "card-a", "card-b")
	moved := false
	for i := 0; i < 240; i++ {
		h.t = float64(i) / 60
		if x, y := h.tremor(0.6); x != 0 || y != 0 {
			t.Fatalf("a gauge at 60 %% shook by %d,%d", x, y)
		}
		x, y := h.tremor(0.95)
		if math.Abs(float64(x)) > tremorPx || math.Abs(float64(y)) > tremorPx {
			t.Fatalf("the tremor at 95 %% is %d,%d, past %v px", x, y, tremorPx)
		}
		if x != 0 || y != 0 {
			moved = true
		}
	}
	if !moved {
		t.Fatal("a gauge at 95 % never shook")
	}
}
