package main

import (
	"path/filepath"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// meanLum is the mean luminance over r in a w-wide RGBA frame.
func meanLum(px []byte, w int, r render.Rect) float64 {
	tot, n := 0.0, 0
	for y := r.Y; y < r.Y+r.H; y++ {
		for x := r.X; x < r.X+r.W; x++ {
			i := (y*w + x) * 4
			if i+2 >= len(px) {
				continue
			}
			tot += 0.2126*float64(px[i]) + 0.7152*float64(px[i+1]) + 0.0722*float64(px[i+2])
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return tot / float64(n)
}

// Round 8's grayed-out hero treatment, generalized in round 10: content
// cards render muted, desaturated and dimmer mid-grays — the faded
// hierarchy is measurable. Content-pane luminance must sit below the
// header's, or the wall has no hierarchy at 3 m.
func TestFadedHierarchy(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("fonts: %v", err)
	}
	sc, err := buildScene(cfg, sans, mono, display, value, "FLOOR", true)
	if err != nil {
		t.Fatal(err)
	}
	store := state.NewStore(nil)
	publishMock(store, "healthy", 5)
	view := store.View()
	for _, p := range sc.all {
		p.Update(2, view)
	}
	w, h := cfg.Layout.CanvasW, cfg.Layout.CanvasH
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: w, Height: h}); err != nil {
		t.Fatal(err)
	}
	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	sc.draw(c, cfg.Layout)
	px := mb.RGBA()

	header := cfg.Layout.RectPx(cfg.Layout.Panes[0].Rect) // "header"
	if cfg.Layout.Panes[0].ID != "header" {
		t.Fatalf("expected header first in the shipped layout, got %q", cfg.Layout.Panes[0].ID)
	}
	hl := meanLum(px, w, header)
	if hl <= 0 {
		t.Fatal("header region is empty")
	}
	content := []string{"cmdcore", "payments", "web", "roster", "desk", "field"}
	for _, id := range content {
		var r render.Rect
		found := false
		for _, spec := range cfg.Layout.Panes {
			if spec.ID == id {
				r = cfg.Layout.RectPx(spec.Rect)
				found = true
			}
		}
		if !found {
			t.Fatalf("pane %q not in the shipped layout", id)
		}
		cl := meanLum(px, w, r)
		if cl >= hl {
			t.Errorf("faded hierarchy broken: %s luminance %.1f >= header %.1f", id, cl, hl)
		}
	}
}

// The header ground fill is opaque (the rail is a painted band) while
// content panes are frosted glass over the atmosphere — measurable by
// drawing each over two different backdrops: an opaque fill is
// backdrop-invariant, a translucent one is not.
func TestHeaderOpaqueGround(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("fonts: %v", err)
	}
	_ = display
	_ = value
	sc, err := buildScene(cfg, sans, mono, display, value, "FLOOR", true)
	if err != nil {
		t.Fatal(err)
	}
	type paneAt struct {
		p pane.Pane
		r render.Rect
	}
	var headerAt, backendsAt paneAt
	for _, spec := range cfg.Layout.Panes {
		for _, p := range sc.all {
			if p.ID() != spec.ID {
				continue
			}
			switch spec.ID {
			case "header":
				headerAt = paneAt{p, cfg.Layout.RectPx(spec.Rect)}
			case "desk":
				backendsAt = paneAt{p, cfg.Layout.RectPx(spec.Rect)}
			}
		}
	}
	if headerAt.p == nil || backendsAt.p == nil {
		t.Fatal("header/backends panes not built")
	}
	drawOver := func(pa paneAt, bg render.Color) []byte {
		mb := render.NewMemoryBackend()
		if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
			t.Fatal(err)
		}
		pa.p.Layout(pa.r, cfg.Theme)
		pa.p.Update(0, panetest.View(&state.Snapshot{Fresh: panetest.Fresh()})) // no motion between the two draws
		c := mb.Canvas()
		c.Clear(bg)
		pa.p.Draw(c)
		return mb.RGBA()
	}
	// diffRect counts differing pixels inside r only (outside the pane
	// the two backdrops legitimately differ).
	diffRect := func(a, b []byte, r render.Rect) int {
		n := 0
		w := cfg.Layout.CanvasW
		for y := r.Y; y < r.Y+r.H; y++ {
			for x := r.X; x < r.X+r.W; x++ {
				i := (y*w + x) * 4
				if i+3 >= len(a) || i+3 >= len(b) {
					continue
				}
				if a[i] != b[i] || a[i+1] != b[i+1] || a[i+2] != b[i+2] {
					n++
				}
			}
		}
		return n
	}
	bgA := render.Color{R: 200, G: 30, B: 30, A: 255}
	bgB := render.Color{R: 30, G: 30, B: 200, A: 255}
	ha := drawOver(headerAt, bgA)
	hb := drawOver(headerAt, bgB)
	// Its rounded corners show what is behind it by design; the plane does not.
	if n := diffRect(ha, hb, headerAt.r.Inset(20)); n != 0 {
		t.Errorf("header ground must be opaque: %d px leaked in %+v", n, headerAt.r.Inset(20))
	}
	pa := drawOver(backendsAt, bgA)
	pb := drawOver(backendsAt, bgB)
	if diffRect(pa, pb, backendsAt.r) == 0 {
		t.Error("content panes must be translucent glass over the atmosphere")
	}
}

// The room stays darker than the glass floating in it: the panes must read against
// the ground, aurora included.
func TestGroundSitsBelowTheGlass(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	w, h := cfg.Layout.CanvasW, cfg.Layout.CanvasH
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: w, Height: h}); err != nil {
		t.Fatal(err)
	}
	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	top := render.Lerp(cfg.Theme.Background, cfg.Theme.Surface, 0.22)
	render.NewAtmosphere(w, h, top, cfg.Theme.Background).Draw(c)
	ground := meanLum(mb.RGBA(), w, render.Rect{X: 0, Y: 150, W: w, H: 850})
	if glass := meanLumOverColor(cfg.Theme.Surface); ground > glass {
		t.Errorf("ground luminance %.1f out-luminances the glass %.1f", ground, glass)
	}
}

// meanLumOverColor is the luminance of a flat fill.
func meanLumOverColor(c render.Color) float64 {
	return 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
}
