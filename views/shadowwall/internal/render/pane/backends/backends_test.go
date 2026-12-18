package backends

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func drawn(t *testing.T, rows string, snap *state.Snapshot) string {
	t.Helper()
	sans, mono := panetest.Fonts(t)
	l := NewList("backends", sans, mono, rows)
	r := render.Rect{X: 0, Y: 0, W: 800, H: 300}
	l.Layout(r, panetest.Theme())
	snap.Fresh = panetest.Fresh()
	l.Update(10, panetest.View(snap))
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: r.W, Height: r.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(panetest.Theme().Background)
	l.Draw(tr)
	if v := tr.Violations(); len(v) > 0 {
		t.Fatalf("backends rows broke ink integrity: %v", v)
	}
	var joined, compact strings.Builder
	for _, tx := range tr.Texts {
		joined.WriteString(tx.S + "\n")
		compact.WriteString(tx.S) // letterspaced labels draw per glyph
	}
	return joined.String() + compact.String()
}

// The rows the layout expects, from the gateway's facts: what is loaded leads,
// a foreign holder's card shows its occupant, and a backend nobody reported
// shows that absence rather than vanishing.
func TestBackendsRows(t *testing.T) {
	t.Parallel()
	got := drawn(t, "card-a,card-b,card-c,slot-a", &state.Snapshot{
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", MemUsed: 7 << 30, MemTotal: 32 << 30},
			{ID: "card-b", Occupant: "RENDER-SVC", MemUsed: 14 << 30, MemTotal: 24 << 30},
		}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Model: "model-a-q5", Online: true, Holder: "coder", Priority: 1, Phase: "active", TokPerSec: 48, HasPace: true},
			{ID: "card-b", Holder: "worker", Priority: 1, Phase: "parked", IdleS: 120},
			{ID: "card-c", Model: "model-c", Online: true},
		}},
	})
	for _, want := range []string{
		"CARD-A", "CARD-B", "CARD-C", "SLOT-A",
		"model-a-q5", "CODER P1 \u00b7 48.0 T/S \u00b7 7.0/32G",
		"RENDER-SVC", "WORKER P1 PARKED 2m \u00b7 14.0/24G",
		"model-c", "NOT REPORTED",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "LAPTOP") || strings.Contains(got, "NO DATA") {
		t.Errorf("a compiled host guess survived:\n%s", got)
	}
}

// A render job running the card: the executor is the white hero and the model it
// runs (RENDER-MODEL) sits in the support where the holder's name used to be; the rate
// keeps the job's own unit.
func TestBackendsRenderRowNamesTheModel(t *testing.T) {
	t.Parallel()
	got := drawn(t, "card-a,card-b", &state.Snapshot{
		GPU: state.GPUStats{Cards: []state.GPUCard{
			{ID: "card-a", MemUsed: 10 << 30, MemTotal: 32 << 30},
		}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Holder: "worker", Priority: 2, Phase: "active", Render: true,
				Model: "RENDER-MODEL", TokPerSec: 1.8, HasPace: true, RateUnit: "it/s"},
			{ID: "card-b", Holder: "worker", Priority: 1, Phase: "parked", IdleS: 300},
		}},
	})
	lines := map[string]bool{}
	for _, s := range strings.Split(got, "\n") {
		lines[s] = true
	}
	// The runner is the cell's white hero line; the model it runs names the work
	// in the support where the holder's name used to sit, with the job's own unit.
	for _, want := range []string{"worker", "RENDER-MODEL P2 · 1.8 IT/S · 10.0/32G", "WORKER P1 PARKED 5m"} {
		if !lines[want] {
			t.Errorf("missing line %q in:\n%s", want, got)
		}
	}
	// The model is the support, not a hero line of its own.
	if lines["RENDER-MODEL"] {
		t.Errorf("the model doubled as a hero line:\n%s", got)
	}
}

// With no layout rows the list is whatever the gateway reports.
func TestBackendsRowsFollowReports(t *testing.T) {
	t.Parallel()
	got := drawn(t, "", &state.Snapshot{Hosts: state.HostRoster{Cards: []state.HostCard{{ID: "card-c", Model: "model-c"}}}})
	if !strings.Contains(got, "CARD-C") || strings.Contains(got, "NOT REPORTED") {
		t.Errorf("reported rows wrong:\n%s", got)
	}
}
