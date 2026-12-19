package main

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// TestLayoutIntegrity is round 7's core gate: on every page (pulse,
// recent, flow, legacy) in every state (healthy, stale, alert mocks and
// the card-overlay state) no text ink may intersect other text ink, no
// text may cross its pane/content boundary, no text may sit on a meter
// bar, and no rendered string may carry debug residue. Overlapping or
// clipped ink is a TEST FAILURE — it can never recur silently.
func TestLayoutIntegrity(t *testing.T) {
	cfg, err := config.Load("../../config")
	if err != nil {
		t.Fatal(err)
	}
	sans, mono, display, value, err := loadFonts(cfg)
	if err != nil {
		// Fonts are runtime-loaded system assets (no font files live in the
		// repo); a host without them cannot run the integrity check. Skip
		// rather than fail — the same convention as the other font-dependent
		// tests in this package (density/hero/lock/hierarchy).
		t.Skipf("no system fonts: %v", err)
	}
	sc, err := buildScene(cfg, sans, mono, display, value, "ANALYZE", true)
	if err != nil {
		t.Fatal(err)
	}
	violations := integrityAll(cfg, sc)
	for _, v := range violations {
		t.Error(v)
	}
	if len(violations) > 0 {
		t.Fatalf("layout integrity: %d violation(s)", len(violations))
	}
}

// TestIntegrityNonVacuous proves the checker is not vacuous: injected
// collisions — an overprint, a clip escape and a value on a meter bar —
// must each be reported (mutation-proven).
func TestIntegrityNonVacuous(t *testing.T) {
	cfg, err := config.Load("../../config")
	if err != nil {
		t.Fatal(err)
	}
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: 400, Height: 200}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	tr.Clear(render.Color{R: 0, G: 0, B: 0, A: 255})

	font, _, _, _, err := loadFonts(cfg)
	if err != nil {
		// Same convention as TestLayoutIntegrity and the package's other
		// font-dependent tests: a host without system fonts cannot run the
		// mutation check; skip rather than fail.
		t.Skipf("no system fonts: %v", err)
	}
	atlas := font.Atlas(24)
	if atlas == nil {
		atlas = font.Atlas(font.Sizes()[len(font.Sizes())-1])
	}
	if atlas == nil {
		t.Skip("no atlas")
	}

	// 1. Overprint: two strings on top of each other.
	tr.DrawText(atlas, "OVERLAP A", 20, 20, render.Color{R: 255, G: 255, B: 255, A: 255})
	tr.DrawText(atlas, "OVERLAP B", 20, 20, render.Color{R: 255, G: 255, B: 255, A: 255})
	// 2. Clip escape: text crossing the canvas edge (root clip).
	tr.DrawText(atlas, "CLIPPED AT EDGE", 380, 20, render.Color{R: 255, G: 255, B: 255, A: 255})
	// 3. Value on a meter bar.
	render.BarMeter(tr, render.Rect{X: 20, Y: 120, W: 200, H: 14}, 0.5,
		render.Color{R: 100, G: 200, B: 255, A: 255}, render.Color{R: 40, G: 40, B: 40, A: 255}, nil)
	tr.DrawText(atlas, "999", 120, 118, render.Color{R: 255, G: 255, B: 255, A: 255})

	violations := tr.Violations()
	joined := strings.Join(violations, "\n")
	for _, want := range []string{"overprint", "clip", "on-bar"} {
		if !strings.Contains(joined, want) {
			t.Errorf("non-vacuous check: %q not reported in:\n%s", want, joined)
		}
	}
}

// TestInkStringAllowlist: rendered strings match the wall-worthy
// allowlist — no TWEEN, no raw ms numbers, no internal ids, ever.
func TestInkStringAllowlist(t *testing.T) {
	good := []string{
		"54° · 214W · 47.6 TOK/S", "LIVE · 3m 12s", "OCCUPANT mg3-shadow · CALLS 3/7",
		"PHONE CAPTURE ACTIVE · TUNNEL UP", "NO NEW", "2 NEW", "18:29 Desk hunt feed",
		"model-demo", "failed unit: mg3-council-autonomous-digest.service", "—",
		"model-a-q5", "model-c", "coder.q5 · model-a-q5", "card-b HELD BY WORKER P1", "job failed: audit-rules · exit-code · 21h",
	}
	for _, s := range good {
		if !render.InkStringOK(s) {
			t.Errorf("allowlist rejected wall string %q", s)
		}
	}
	bad := []string{
		"HERO BACKEND OFFLINE · TWEEN 450MS", "tween 700ms", "fade 200",
		"gpu-card-a_util_warn", "took 0x1f4 ms", "layout px 23",
	}
	for _, s := range bad {
		if render.InkStringOK(s) {
			t.Errorf("allowlist accepted debug string %q", s)
		}
	}
}
