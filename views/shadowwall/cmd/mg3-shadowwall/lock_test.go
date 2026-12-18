package main

import (
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The budget (PLAN.md): the steady-state frame allocates nothing. A wall that runs for
// weeks at 60 fps must not lean on the collector, and a repeated allocation here is
// how the render loop quietly stops being off the probes' path.
func TestSteadyStateFrameAllocatesNothing(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("fonts: %v", err)
	}
	sc, err := buildScene(cfg, sans, mono, display, value, "TEST", true)
	if err != nil {
		t.Fatal(err)
	}
	store := state.NewStore(nil)
	publishMock(store, "alert", 5)
	view := store.View()
	for _, p := range sc.all {
		p.Update(5, view)
	}
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		t.Fatal(err)
	}
	c := mb.Canvas()
	frame := func() {
		sc.atmo.Update(1.0 / 60)
		for _, p := range sc.all {
			p.Update(1.0/60, view)
		}
		c.Clear(cfg.Theme.Background)
		sc.draw(c, cfg.Layout)
	}
	frame()
	if got := testing.AllocsPerRun(3, frame); got != 0 {
		t.Fatalf("a steady frame allocates %v times", got)
	}
}
