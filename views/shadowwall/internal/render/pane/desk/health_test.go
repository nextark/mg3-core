package desk

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// titleFacts draws the console and returns the strings on its title row.
func titleFacts(t *testing.T, view state.View) []string {
	t.Helper()
	sans, mono := panetest.Fonts(t)
	th := panetest.Theme()
	c := NewConsole("desk", sans, mono)
	c.Layout(slot, th)
	c.Update(10, view)
	mb := render.NewMemoryBackend()
	if err := mb.Init(render.BackendConfig{Width: slot.W, Height: slot.H}); err != nil {
		t.Fatal(err)
	}
	tr := render.NewInkTracker(mb.Canvas())
	mb.Canvas().Clear(th.Background)
	c.Draw(tr)
	var facts []string
	for _, tx := range tr.Texts {
		if tx.Y < c.TitleBottom(slot) {
			facts = append(facts, tx.S)
		}
	}
	return facts
}

func hasFact(facts []string, want string) bool {
	for _, f := range facts {
		if f == want {
			return true
		}
	}
	return false
}

// What Desk says of itself is named on the title row: DOWN with its age (even while
// the desk is stale with it), DEGRADED and MIRROR STALE beside the read. A Desk
// state that is itself stale is never read for DOWN: its words are old.
func TestConsoleNamesDeskHealth(t *testing.T) {
	t.Parallel()
	view := func(m state.Desk, f state.Freshness) state.View {
		return panetest.View(&state.Snapshot{Market: sample("down"), Desk: m, Fresh: f})
	}
	deskStale := func() state.Freshness { // host-a down takes the desk's prices with it
		f := panetest.Fresh()
		f.Market.LastOK = panetest.Now().Add(-90 * time.Second)
		return f
	}
	down := state.Desk{Hero: state.DeskHealthDown, HealthDownS: 12 * 60}
	for name, tc := range map[string]struct {
		v    state.View
		want string
	}{
		"down":               {view(down, panetest.Fresh()), "DOWN · 12m"},
		"down with the desk": {view(down, deskStale()), "DOWN · 12m"},
		"degraded":           {view(state.Desk{Hero: state.DeskHealthDegraded}, panetest.Fresh()), "DEGRADED"},
		"mirror stale":       {view(state.Desk{Hero: state.DeskMirrorStale}, panetest.Fresh()), "MIRROR STALE"},
		"well":               {view(state.Desk{Hero: state.DeskRegime}, panetest.Fresh()), "READ 10m"},
	} {
		if facts := titleFacts(t, tc.v); !hasFact(facts, tc.want) {
			t.Errorf("%s: %q not on the title row: %q", name, tc.want, facts)
		}
	}

	f := panetest.Fresh()
	f.Desk.LastOK = panetest.Now().Add(-41 * time.Minute)
	f.Desk.LastError = "deskmon: x: malformed"
	facts := titleFacts(t, view(down, f))
	if hasFact(facts, "DOWN · 12m") || !hasFact(facts, "STALE · 41m") {
		t.Errorf("a stale Desk state spoke its old DOWN: %q", facts)
	}
}
