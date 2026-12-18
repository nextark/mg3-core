package cmdcore

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Quiet state (round 8, kept in round 10): when the backend is offline
// or the queue is empty the pane is a designed structure, never a void —
// em-dash rows, the QUEUE CLEAR motif, the NO MODEL ACTIVE wording — and
// no orphan labels (ink integrity: nothing overprints or clips).
func TestQuietStateStructure(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	k := NewCore("cmdcore", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 800, H: 600}
	k.Layout(r, panetest.Theme())
	k.Update(10, panetest.View(&state.Snapshot{
		Command: state.CommandCore{Hero: state.CommandListening, BackendOnline: false},
		Queue:   state.QueueTable{},
		Fresh:   panetest.Fresh(),
	}))
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	k.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("quiet state has orphan labels: %v", v)
	}
	joined := ""
	compact := ""
	for _, tx := range tr.Texts {
		joined += tx.S + " "
		compact += tx.S
	}
	if !strings.Contains(joined, "NO MODEL ACTIVE") && !strings.Contains(compact, "NO MODEL ACTIVE") {
		t.Error("offline wording missing (never BACKEND OFFLINE)")
	}
	if strings.Contains(joined, "BACKEND OFFLINE") || strings.Contains(compact, "BACKEND OFFLINE") {
		t.Error("banned wording rendered")
	}
	// Motifs draw letterspaced (one ink entry per glyph, spaces too).
	if !strings.Contains(compact, "QUEUE CLEAR") && !strings.Contains(joined, "QUEUE CLEAR") {
		t.Error("queue quiet motif missing")
	}
	// The CARD-C card line is gone (operator 2026-12-10): no card row says
	// anything about a card in the quiet state.
	if strings.Contains(compact, "NOT REPORTED") || strings.Contains(compact, "NOTHING LOADED") {
		t.Error("card row wording rendered: the CARD-C line came out")
	}
}
