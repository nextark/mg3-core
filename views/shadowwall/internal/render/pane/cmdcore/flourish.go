package cmdcore

import (
	"math"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/legacy"
)

// Flourish — the Drift drift (round 9): short canonical messages from
// pane/legacy appear beside the MG3 WALL hero as occasional
// flourishes: a brief, slow horizontal drift between long rests. The
// schedule is deterministic (same timeline at any frame rate), budgeted
// (duty cycle < 25% — "occasional", never wallpaper) and allocation-free.
type Flourish struct {
	t float64
}

const (
	flourishPeriod = 27.0 // seconds between appearances
	flourishDur    = 5.0  // seconds one message drifts through
)

// FlourishMessages is the flat rotation of short canonical messages
// (legacy entry messages + the epigraph), built once at init.
var FlourishMessages = buildFlourishMessages()

func buildFlourishMessages() []string {
	var out []string
	for _, e := range legacy.Entries {
		for _, m := range e.Messages {
			if len(m) > 0 && len(m) <= 22 {
				out = append(out, m)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, legacy.Epigraph[0])
	}
	return out
}

// Update advances the flourish clock (dt-based, deterministic).
func (f *Flourish) Update(dt float64) {
	if dt > 0 {
		f.t += dt
	}
}

// Active reports whether a flourish is drifting right now.
func (f *Flourish) Active() bool { return f.phase() >= 0 }

// phase returns the in-appearance phase in [0,1), or -1 at rest.
func (f *Flourish) phase() float64 {
	ph := math.Mod(f.t, flourishPeriod) / flourishDur
	if ph >= 1 {
		return -1
	}
	return ph
}

// Message returns the current flourish message ("" at rest). The index
// advances one per appearance — deterministic across runs.
func (f *Flourish) Message() string {
	ph := f.phase()
	if ph < 0 || len(FlourishMessages) == 0 {
		return ""
	}
	ep := int(f.t / flourishPeriod)
	return FlourishMessages[ep%len(FlourishMessages)]
}

// Drift returns the horizontal drift position in [0,1] (slow left-to-
// right passage while the message is up, 0 at rest).
func (f *Flourish) Drift() float64 {
	ph := f.phase()
	if ph < 0 {
		return 0
	}
	// sine ease: slow in, slow out — a drift, not a slide
	return 0.5 - 0.5*math.Cos(math.Pi*ph)
}

// Strength returns the fade envelope in [0,1] (0 at rest): quick fade-in,
// slow fade-out so the message "drifts through".
func (f *Flourish) Strength() float64 {
	ph := f.phase()
	if ph < 0 {
		return 0
	}
	if ph < 0.2 {
		return ph / 0.2
	}
	return (1 - ph) / 0.8
}
