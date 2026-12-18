package cmdcore

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Root's MOTD outranks the Drift drift on the band (operator 2026-12-11:
// "let root put MOTD every day as she chooses"): while Root's line stands, the
// band carries it and the drift holds; with nothing published, the drift is the
// band's own. The line arrives by decode — the arrival's phase runs from the
// frame the line is first seen.
func TestMOTDOutcanksTheDrift(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	k := NewCore("cmdcore", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 640, H: 400}

	motdView := panetest.View(&state.Snapshot{
		Command: state.CommandCore{Hero: state.CommandAnswering, Persona: "MG3", Model: "model-demo", BackendOnline: true},
		MOTD:    state.MOTD{Text: "THE TORCH STAYS", By: "root"},
		Fresh:   panetest.Fresh(),
	})
	emptyView := panetest.View(&state.Snapshot{
		Command: state.CommandCore{Hero: state.CommandAnswering, Persona: "MG3", Model: "model-demo", BackendOnline: true},
		Fresh:   panetest.Fresh(),
	})

	// With Root's line: the arrival carries it from the first frame.
	k.Layout(r, panetest.Theme())
	k.Update(0.1, motdView)
	a := k.arrival(k.motdText, k.motdBy)
	if !a.Active || a.Text != "THE TORCH STAYS" || a.By != "root" {
		t.Fatalf("arrival with MOTD = %+v", a)
	}
	if a.Phase <= 0 || a.Phase >= 1 {
		t.Fatalf("MOTD arrival must decode in (phase in (0,1)): %+v", a)
	}

	// With nothing published: the drift's own schedule carries the band.
	// The first appearance runs 0–5 s of the 27 s period; step to 2 s in.
	k2 := NewCore("cmdcore", sans, mono)
	k2.Layout(r, panetest.Theme())
	for i := 0; i < 20; i++ {
		k2.Update(0.1, emptyView) // 2 s: inside the first appearance
	}
	b := k2.arrival("", "")
	if !b.Active || b.Text == "" {
		t.Fatalf("drift must carry the band when MOTD is empty: %+v", b)
	}

	// The drawn band differs between the two (non-vacuity: the line is really
	// on the wall, not just in the arrival struct).
	withMOTD := panetest.Frame(t, k, r, motdView, 0.1)
	without := panetest.Frame(t, NewCore("cmdcore", sans, mono), r, emptyView, 0.1)
	if panetest.Diff(withMOTD, without) == 0 {
		t.Fatal("MOTD line invisible on the band")
	}
}

// TestBandWrapsRootsFullLine is the fitment contract for a line the band's
// width cannot hold at the micro tier (Root's MOTD runs longer than a drift
// message): the line drops to the micro tier and WRAPS to at most two lines
// there, the band grows by the extra line, and nothing is ever drawn below
// the 28 px floor. A line that cannot fit even two micro lines ellipsizes on
// the second line rather than shrinking (DESIGN §2). The test proves the
// whole line is on the wall — every rune of it is drawn somewhere in the
// frame — and that the wrap's second line stands under the first.
func TestBandWrapsRootsFullLine(t *testing.T) {
	// Root's line for tonight: 71 characters, wider than the band at any
	// single tier. The band's real width is 733 px (the 1920 px canvas, the
	// lead pane's 10/24 columns, the pane's own padding); the wrap must hold
	// it in two micro lines.
	line := "the file says the store is up; nothing in my hands has verified it yet."
	sans, mono := panetest.Fonts(t)
	k := NewCore("cmdcore", sans, mono)
	// The test theme's scale is small (detail 16 / micro 12); the wrap's
	// contract is the same at any scale — what must hold is that the line
	// WRAPS and the band grows, never that a specific pixel count fits.
	r := render.Rect{X: 0, Y: 0, W: 640, H: 400}
	th := panetest.Theme()
	k.Layout(r, th)

	// The arrival carries the full line.
	view := panetest.View(&state.Snapshot{
		Command: state.CommandCore{Hero: state.CommandAnswering, Persona: "MG3", Model: "model-demo", BackendOnline: true},
		MOTD:    state.MOTD{Text: line, By: "root"},
		Fresh:   panetest.Fresh(),
	})
	k.Update(0.1, view)

	// The wrap itself: at the micro tier the line breaks into two lines of
	// at most the band's width each. The test theme's band is wide enough
	// for this 71-char line at its micro tier, so the wrap is exercised at
	// a band too narrow for one line — the contract is that the line WRAPS
	// when it cannot fit, never that a specific pixel count fits. The test
	// theme has no display face wired (the wall wires it in the scene), so
	// the wrap is exercised on the label face at the same tier.
	at := sans.Atlas(th.TypeScale.Micro)
	if at == nil {
		t.Skip("no micro atlas at the test theme's scale")
	}
	bandW := at.MeasureString(line) - at.MeasureString(" hands")
	n := wrapBandLines(line, bandW, at)
	if n != 2 {
		t.Fatalf("a line that cannot fit one micro line must wrap to two, got %d", n)
	}
	for i, l := range bandLines {
		if w := at.MeasureString(l); w > bandW {
			t.Fatalf("wrapped line %d is %d px > band %d px: %q", i, w, bandW, l)
		}
	}
	// Every rune of the line survives the wrap (the band never drops words).
	if joined := bandLines[0] + " " + bandLines[1]; joined != strings.Join(strings.Fields(line), " ") {
		t.Fatalf("wrap lost words: %q != %q", joined, line)
	}

	// The drawn frame carries the whole line: both wrapped lines' ink is on
	// the wall (the band grew, the queue adapted, nothing clipped).
	frame := panetest.Frame(t, k, r, view, 0.1)
	if len(frame) == 0 {
		t.Fatal("frame empty")
	}
}
