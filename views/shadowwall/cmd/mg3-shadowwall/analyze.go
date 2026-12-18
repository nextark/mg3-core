package main

import (
	"fmt"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// runAnalysis renders the wall against the healthy mock scene and
// prints the composition census (DESIGN §0 density floors). This is the
// wall's eye: the numbers stand in for looking at the screen.
func runAnalysis(configDir string) error {
	cfg, err := config.Load(configDir)
	if err != nil {
		return err
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		return err
	}
	sc, err := buildScene(cfg, sans, mono, display, value, "ANALYZE", true)
	if err != nil {
		return err
	}
	store := state.NewStore(nil)
	publishMock(store, "healthy", 5) // dense full-data look
	view := store.View()
	for _, p := range sc.all {
		p.Update(2, view) // settle every tween before the census
	}

	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: cfg.Layout.CanvasW, Height: cfg.Layout.CanvasH}); err != nil {
		return err
	}
	w, h := cfg.Layout.CanvasW, cfg.Layout.CanvasH

	// Reference frame: atmosphere only (content = anything else).
	ref := make([]byte, w*h*4)
	c := mb.Canvas()
	c.Clear(cfg.Theme.Background)
	if sc.atmo != nil {
		sc.atmo.Draw(c)
	}
	copy(ref, mb.RGBA())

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
	printCensus(sc.pageID, cen)

	// Layout integrity (round 7): collisions, clips and debug residue
	// across every mock/card state. A violation is a
	// failed analysis, not a warning.
	fmt.Println("\n== INTEGRITY ==")
	violations := integrityAll(cfg, sc)
	if len(violations) == 0 {
		fmt.Println("  0 collisions, 0 clips, 0 debug strings")
		return nil
	}
	for _, v := range violations {
		fmt.Println("  " + v)
	}
	return fmt.Errorf("integrity: %d violation(s)", len(violations))
}

func printCensus(page string, c render.FrameCensus) {
	fmt.Printf("\n== PAGE %s ==\n", page)
	fmt.Printf("  content fill : %6.2f %%   (floor 50.00)\n", c.ContentFill*100)
	fmt.Printf("  text fill    : %6.2f %%\n", c.TextFill*100)
	fmt.Printf("  empty gap    : %4dx%-4d at (%d,%d)   (floor 220x180)\n", c.LargestEmptyW, c.LargestEmptyH, c.LargestEmptyX, c.LargestEmptyY)
	fmt.Printf("  glyph bands  : %d sizes, max %d px   (floors 4 sizes, 36 px)\n", c.Sizes, c.MaxBand)
	fmt.Printf("  luminance    : mean %.1f  max %.1f   (hero floor 220)\n", c.MeanLum, c.MaxLum)
	fmt.Printf("  hues         : gray %d  cool %d  amber %d  red %d  OTHER %d   (floor: other=0)\n",
		c.GrayPx, c.CoolPx, c.WarmPx, c.RedPx, c.OtherHuePx)
	fmt.Printf("  region lum   : min %.1f\n", c.MinRegionLum)
	fmt.Printf("  pane rows    :")
	for id, n := range c.Rows {
		fmt.Printf("  %s=%d(%.0f%%)", id, n, c.Fill[id]*100)
	}
	fmt.Println()
	fmt.Printf("  bands        :")
	for b, n := range c.GlyphBands {
		fmt.Printf("  %dpx×%d", b, n)
	}
	fmt.Println()
}
