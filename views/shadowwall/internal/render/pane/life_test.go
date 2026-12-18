package pane

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
)

// The life clock only runs while the pane is live: a stale pane's glitches and sparks
// stop with its motion.
func TestLifeClockFreezesWhileStale(t *testing.T) {
	t.Parallel()
	b := NewBase(nil, nil) // the clocks need no fonts
	b.Layout(render.Rect{X: 0, Y: 0, W: 400, H: 300}, config.Theme{})
	b.Advance(0.5, false)
	b.Advance(3, true)
	if got := b.Clock(); got != 0.5 {
		t.Fatalf("clock = %v after 0.5 s live and 3 s stale, want 0.5", got)
	}
}

// The title glitch and the rule spark are rare and never early: a pane that has just
// started shows neither, each lands at the end of its own period, each is gone within
// its window, and two panes at different places never land together.
func TestTitleGlitchAndRuleSparkAreRareAndLate(t *testing.T) {
	t.Parallel()
	b := NewBase(nil, nil)
	b.Layout(render.Rect{X: 0, Y: 0, W: 400, H: 300}, config.Theme{}) // phase 0
	b.t = 2
	if _, _, on := b.titleGlitch(7); on {
		t.Fatal("a title glitched two seconds in")
	}
	if _, on := b.ruleSpark(); on {
		t.Fatal("a rule sparked two seconds in")
	}
	// The first period's end is silent: a pane whose stagger puts a period end just
	// after the start stays quiet until the end of its second period.
	b.t = glitchPeriod - glitchOn/2
	if _, _, on := b.titleGlitch(7); on {
		t.Fatal("a title glitched at the end of its first period")
	}
	b.t = 2*glitchPeriod - glitchOn*(1-glitchSplit/2)
	if i, beat, on := b.titleGlitch(7); !on || i < 0 || i >= 7 || beat >= glitchSplit {
		t.Fatalf("at the end of the second period the title should split first, got glyph %d beat %v %v", i, beat, on)
	}
	b.t = 2*glitchPeriod - glitchOn*(1-(glitchSplit+glitchFlip)/2)
	if i, beat, on := b.titleGlitch(7); !on || i < 0 || i >= 7 || beat < glitchSplit || beat >= glitchFlip {
		t.Fatalf("then the glyphs should flip, got glyph %d beat %v %v", i, beat, on)
	}
	b.t = 2*glitchPeriod - glitchOn*(1-(1+glitchFlip)/2)
	if _, beat, on := b.titleGlitch(7); !on || beat < glitchFlip {
		t.Fatalf("then the echoes should settle, got beat %v %v", beat, on)
	}
	b.t = 2*glitchPeriod + 1
	if _, _, on := b.titleGlitch(7); on {
		t.Fatal("the glitch outlived its window")
	}
	b.t = sparkPeriod - sparkRun/2
	if _, on := b.ruleSpark(); on {
		t.Fatal("a rule sparked at the end of its first period")
	}
	b.t = 2*sparkPeriod - sparkRun - 0.01
	if _, on := b.ruleSpark(); on {
		t.Fatal("the rule sparked before its run")
	}
	b.t = 2*sparkPeriod - sparkRun/2
	if p, on := b.ruleSpark(); !on || p < 0.4 || p > 0.6 {
		t.Fatalf("mid-run the spark should sit near the middle of the rule, got %v %v", p, on)
	}
	b.t = 2*sparkPeriod + 0.01
	if _, on := b.ruleSpark(); on {
		t.Fatal("the spark outlived its run")
	}
	other := NewBase(nil, nil)
	other.Layout(render.Rect{X: 900, Y: 600, W: 400, H: 300}, config.Theme{}) // a different place
	b.t, other.t = 2*sparkPeriod-sparkRun/2, 2*sparkPeriod-sparkRun/2
	_, onA := b.ruleSpark()
	_, onB := other.ruleSpark()
	if !onA {
		t.Fatal("the pane at phase 0 should spark at the end of its second period")
	}
	if onB {
		t.Fatal("two panes at different places sparked together")
	}
}
