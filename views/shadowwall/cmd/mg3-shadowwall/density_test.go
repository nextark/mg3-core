package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// TestDensityFloors asserts the DESIGN §0 "Density floors" contract
// against the healthy mock frame for EVERY page, measured through the
// same census the operator reviews (--analyze). The wall is designed
// without eyes; these numbers are the eye-check.
func TestDensityFloors(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config"))
	if err != nil {
		t.Fatalf("shipped config: %v", err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		t.Skipf("no system fonts: %v", err)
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
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		t.Fatal(err)
	}
	w, h := cfg.Layout.CanvasW, cfg.Layout.CanvasH

	ref := make([]byte, w*h*4)
	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	if sc.atmo != nil {
		sc.atmo.Draw(c)
	}
	copy(ref, mb.RGBA())

	{
		c = mb.Canvas()
		c.Clear(cfg.Theme.Background)
		sc.draw(c, cfg.Layout)

		rects := map[string]render.Rect{}
		for _, spec := range cfg.Layout.Panes {
			if onWall(cfg.Layout, spec.ID) {
				rects[spec.ID] = cfg.Layout.RectPx(spec.Rect)
			}
		}
		cen := render.Census(mb.RGBA(), ref, w, h, rects)
		page := sc.pageID

		// Floor 1: fill ≥ 50%; no empty gap larger than 220×180.
		if cen.ContentFill < 0.50 {
			t.Errorf("page %s: content fill %.2f < 0.50", page, cen.ContentFill)
		}
		if cen.LargestEmptyW > 220 && cen.LargestEmptyH > 180 {
			t.Errorf("page %s: empty gap %dx%d exceeds 220x180 at (%d,%d)",
				page, cen.LargestEmptyW, cen.LargestEmptyH, cen.LargestEmptyX, cen.LargestEmptyY)
		}
		// Floor 3: a lead set large — the biggest glyphs reach the strip tier's ink
		// (a 56 px light face), ≥ 4 distinct sizes. The 96 px hero floor went with the
		// state word (M9: the ops room sets its lead in a lighter, smaller face).
		if cen.MaxBand < 36 {
			t.Errorf("page %s: lead glyph height %d < 36", page, cen.MaxBand)
		}
		if cen.Sizes < 4 {
			t.Errorf("page %s: only %d glyph sizes (< 4)", page, cen.Sizes)
		}
		// Palette rule (round 4): grayscale + soft cool + amber + crit red.
		if cen.OtherHuePx > 0 {
			t.Errorf("page %s: %d px outside the palette (gray/cool/amber/red)",
				page, cen.OtherHuePx)
		}
		// Floor 4: the text reads white, not gray — max luminance ≥ 220. The halo floor
		// went with the glows (M9: no text halos in the ops room).
		if cen.MaxLum < 220 {
			t.Errorf("page %s: max luminance %.0f < 220", page, cen.MaxLum)
		}
		// Floor 2: a scene panel says something: more than its title. Filler rows
		// to reach a count are what this used to buy.
		for id, n := range cen.Rows {
			kind := ""
			for _, spec := range cfg.Layout.Panes {
				if spec.ID == id {
					kind = spec.Kind
				}
			}
			if strings.HasPrefix(kind, "chrome.") || kind == "" {
				continue
			}
			if n < 3 {
				t.Errorf("page %s: pane %s (%s) has %d row bands (< 3)", page, id, kind, n)
			}
		}
	}
}
