package render

import "time"

// MaxFlipsPerSec is the DESIGN.md §4 photosensitivity cap: no full-screen
// luminance change more than 3 times per second.
const MaxFlipsPerSec = 3

// flipWindow is the rolling window FlipGuard counts flips in.
const flipWindow = time.Second

// FlipGuard rate-limits discrete large-area luminance flips (DESIGN §4).
//
// Composition contract (enforced by scene code, verified by tests):
//   - continuous luminance changes (tweens, cross-fades, dim fades) are
//     NOT flips and never pass through this guard;
//   - every discrete change covering more than ~25% of the canvas must be
//     admitted by Allow first; rejected changes are deferred or faded.
//
// The wall's scene content (text on steady dark surfaces) has exactly one
// class of discrete large-area change: whole-pane dim state. Dimming is
// rendered as a 200 ms fade tween, so the guard exists for page-level and
// future whole-scene changes as the hard backstop.
type FlipGuard struct {
	times [MaxFlipsPerSec]time.Time
	n     int
}

// Allow admits one large-area flip now if fewer than MaxFlipsPerSec were
// admitted in the trailing second. The returned bool is the admission.
func (g *FlipGuard) Allow(now time.Time) bool {
	limit := now.Add(-flipWindow)
	kept := 0
	for i := 0; i < g.n; i++ {
		if g.times[i].After(limit) {
			g.times[kept] = g.times[i]
			kept++
		}
	}
	g.n = kept
	if g.n >= MaxFlipsPerSec {
		return false
	}
	g.times[g.n] = now
	g.n++
	return true
}
