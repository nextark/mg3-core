package main

import (
	"fmt"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// integrityScan renders the wall against one mock state
// and returns every layout-integrity violation: overprinted text ink,
// text clipped at a pane boundary, text on a meter bar, and debug
// residue in rendered strings (round 7 — the analyzer's collision eye).
func integrityScan(cfg config.Config, sc *scene, store *state.Store, variant string) []string {
	publishMock(store, variant, 5)
	view := store.View()
	for _, p := range sc.all {
		p.Update(2, view) // settle every tween before the scan
	}

	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		return []string{fmt.Sprintf("integrity: backend init: %v", err)}
	}

	var out []string
	for phase := 0; phase < 4; phase++ {
		if phase > 0 {
			// Scroll-phase sweep: marquee/ticker offsets move every
			// frame — every phase must be collision-free.
			for _, p := range sc.all {
				p.Update(1.7, view)
			}
		}
		tr := render.NewInkTracker(mb.Canvas())
		tr.Clear(cfg.Theme.Background)
		sc.draw(tr, cfg.Layout)
		for _, v := range tr.Violations() {
			out = append(out, fmt.Sprintf("page %s [%s p%d]: %s", sc.pageID, variant, phase, v))
		}
		for _, t := range tr.Texts {
			if !render.InkStringOK(t.S) {
				out = append(out, fmt.Sprintf("page %s [%s p%d]: debug string %q", sc.pageID, variant, phase, t.S))
			}
			if t.Px < config.FloorMicro {
				out = append(out, fmt.Sprintf("page %s [%s p%d]: %q at %d px, below the %d px floor",
					sc.pageID, variant, phase, t.S, t.Px, config.FloorMicro))
			}
		}
	}
	return out
}

// integrityAll runs every integrity case the wall can be in.
func integrityAll(cfg config.Config, sc *scene) []string {
	var out []string
	for _, variant := range []string{"healthy", "stale", "alert", "offline"} {
		out = append(out, integrityScan(cfg, sc, state.NewStore(nil), variant)...)
	}
	return out
}
