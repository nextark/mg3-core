package main

import (
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/cmdcore"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The brand mark is the operator's "big and glowing" hero (MG3 WALL):
// at every pane size it must fit its slot without ink leaving the pane.
// Measured with the real wall fonts (the display face has the alphabet
// the hero needs) and the ink tracker — the same discipline the layout
// integrity pass enforces across the wall.
func TestHeroFitsSlot(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	sans, mono, display, _, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("fonts: %v", err)
	}
	for _, r := range []render.Rect{
		{X: 0, Y: 0, W: 400, H: 300},
		{X: 0, Y: 0, W: 800, H: 600},
		{X: 0, Y: 0, W: 1920, H: 1200},
	} {
		k := cmdcore.NewCore("cmdcore", sans, mono)
		k.SetDisplay(display)
		k.Layout(r, cfg.Theme)
		k.Update(10, panetest.View(&state.Snapshot{
			Command: state.CommandCore{Hero: state.CommandListening, Persona: "MG3",
				Model: "model-demo", BackendOnline: true},
			Fresh: panetest.Fresh(),
		}))
		mb := render.NewMemoryBackend()
		if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
			t.Fatal(err)
		}
		tr := render.NewInkTracker(mb.Canvas())
		mb.Canvas().Clear(cfg.Theme.Background)
		k.Draw(tr)
		if v := tr.Violations(); len(v) > 0 {
			t.Fatalf("%v: hero fit broke ink integrity: %v", r, v)
		}
		sawHero := false
		for _, tx := range tr.Texts {
			if tx.S == "LISTENING" {
				sawHero = true
				if tx.X < r.X || tx.X+tx.W > r.X+r.W || tx.Y < r.Y || tx.Y+tx.H > r.Y+r.H {
					t.Fatalf("%v: hero ink %q box %v outside the slot", r, tx.S,
						render.Rect{X: tx.X, Y: tx.Y, W: tx.W, H: tx.H})
				}
			}
		}
		if !sawHero {
			t.Fatalf("%v: state word not drawn", r)
		}
	}
}
