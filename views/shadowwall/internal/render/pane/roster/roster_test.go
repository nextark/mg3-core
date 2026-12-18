package roster

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestRosterRendersSessions(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	r := NewRoster("roster", sans, mono)
	rect := render.Rect{X: 0, Y: 0, W: 400, H: 260}
	snap := &state.Snapshot{
		ROSTER: state.Roster{Sessions: []state.RosterSession{
			{Agent: "card-a-model-c", Session: "wall-recode", State: state.SessionWorking, Focus: "M3 panes"},
			{Agent: "card-c-coder", Session: "flame-index", State: state.SessionIdle, Focus: "slow"},
			{Agent: "desk-flow", Session: "phone-lab", State: state.SessionBlocked, Focus: "tunnel"},
		}},
		Fresh: panetest.Fresh(),
	}
	frame := panetest.Frame(t, r, rect, panetest.View(snap), 10)
	if panetest.Diff(frame, panetest.Frame(t, r, rect, panetest.View(&state.Snapshot{Fresh: panetest.Fresh()}), 10)) == 0 {
		t.Fatal("sessions render the same as none")
	}
	if !panetest.HasColor(frame, panetest.Theme().Active, 6) ||
		!panetest.HasColor(frame, panetest.Theme().Crit, 6) {
		t.Fatal("status dots missing semantic colors")
	}
}

// Valid-empty (fresh, zero sessions) is a designed state at full
// brightness; never-published (zero-value) dims with the stale label.
func TestRosterZeroValueVsValidEmpty(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	r := NewRoster("roster", sans, mono)
	rect := render.Rect{X: 0, Y: 0, W: 400, H: 260}

	validEmpty := panetest.Frame(t, r, rect,
		panetest.View(&state.Snapshot{Fresh: panetest.Fresh()}), 10)
	zeroValue := panetest.Frame(t, r, rect,
		panetest.View(&state.Snapshot{}), 10)

	if panetest.Diff(validEmpty, zeroValue) == 0 {
		t.Fatal("valid-empty and zero-value indistinguishable")
	}
	if panetest.MaxLum(validEmpty) < 100 {
		t.Fatal("valid-empty dimmed (designed state)")
	}
	body := render.Rect{Y: r.TitleBottom(rect), W: rect.W, H: rect.H - r.TitleBottom(rect)}
	if panetest.MaxLumIn(zeroValue, body) >= panetest.MaxLumIn(validEmpty, body) {
		t.Fatal("zero-value not dimmed")
	}
	if !panetest.HasColor(zeroValue, panetest.Theme().Warn, 3) {
		t.Fatal("undimmed stale label missing on zero-value")
	}
}

func TestRosterStaleDims(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	r := NewRoster("roster", sans, mono)
	rect := render.Rect{X: 0, Y: 0, W: 400, H: 260}
	snap := &state.Snapshot{
		ROSTER: state.Roster{Sessions: []state.RosterSession{
			{Agent: "a", Session: "b", State: state.SessionWorking, Focus: "c"},
		}},
	}
	snap.Fresh = panetest.Fresh()
	live := panetest.Frame(t, r, rect, panetest.View(snap), 10)
	snap.Fresh = panetest.Aged(90 * time.Second)
	stale := panetest.Frame(t, r, rect, panetest.View(snap), 10)
	if panetest.Diff(live, stale) == 0 {
		t.Fatal("stale frame identical")
	}
	body := render.Rect{Y: r.TitleBottom(rect), W: rect.W, H: rect.H - r.TitleBottom(rect)}
	if panetest.MaxLumIn(stale, body) > 130 {
		t.Fatal("stale content not dimmed")
	}
}
