package main

import (
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// referenceFrame renders atmosphere alone — panes must paint SOMETHING
// above it (the M3 wiring bug drew a blank wall; atmosphere makes
// "non-background pixels" trivially true, so the check is relative).
func referenceFrame(t *testing.T, sc *scene, cfg config.Config) []byte {
	t.Helper()
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		t.Fatal(err)
	}
	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	if sc.atmo != nil {
		sc.atmo.Draw(c)
	}
	return append([]byte(nil), mb.RGBA()...)
}

// The full home scene from the shipped config must actually render:
// every pane laid out and drawing above the atmosphere.
func TestSceneRendersEveryPane(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("no system fonts: %v", err)
	}
	sc, err := buildScene(cfg, sans, mono, display, value, "MEMORY", true)
	if err != nil {
		t.Fatal(err)
	}

	// Mock data straight through the store (alert variant: the alert band
	// must draw too).
	store := state.NewStore(nil)
	publishMock(store, "alert", 5)
	view := store.View()
	for _, p := range sc.all {
		p.Update(10, view) // large dt settles every tween before capture
	}

	ref := referenceFrame(t, sc, cfg)
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		t.Fatal(err)
	}

	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	sc.draw(c, cfg.Layout)
	pix := mb.RGBA()
	for _, spec := range cfg.Layout.Panes {
		if !onWall(cfg.Layout, spec.ID) {
			continue
		}
		r := cfg.Layout.RectPx(spec.Rect)
		changed := 0
		for y := r.Y; y < r.Y+r.H; y++ {
			for x := r.X; x < r.X+r.W; x++ {
				i := (y*cfg.Layout.CanvasW + x) * 4
				if pix[i] != ref[i] || pix[i+1] != ref[i+1] || pix[i+2] != ref[i+2] {
					changed++
				}
			}
		}
		if changed == 0 {
			t.Errorf("pane %s (%s) drew nothing above the atmosphere", spec.ID, spec.Kind)
		}
	}
}

// The mock feeder must fill every schema domain (the operator's 3 m
// review sees the whole home scene, not half-empty panes).
func TestMockCoversAllDomains(t *testing.T) {
	store := state.NewStore(nil)
	publishMock(store, "alert", 0)
	v := store.View()
	for _, d := range state.Domains {
		st := v.Status(v.Now, d)
		if st.Level != state.LevelFresh {
			t.Errorf("domain %s not fresh in mock: %+v", d, st)
		}
	}
	if len(v.GPU.Cards) != 2 || len(v.ROSTER.Sessions) != 6 {
		t.Fatalf("mock gpu/roster thin: %+v %+v", v.GPU, v.ROSTER)
	}
	if len(v.Alerts.Items) == 0 || len(v.Incidents) == 0 {
		t.Fatal("mock alerts/incidents empty")
	}
}
