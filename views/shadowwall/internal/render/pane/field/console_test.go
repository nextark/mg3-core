package field

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane/panetest"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func fieldView(m state.Field, fresh state.Freshness) state.View {
	return panetest.View(&state.Snapshot{Field: m, Fresh: fresh})
}

func TestConsoleHeroAndMetrics(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	c := NewConsole("field", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 320, H: 220}
	active := panetest.Frame(t, c, r, fieldView(state.Field{
		Hero: state.FieldPhoneCaptureActive, VM: "ON", Capture: "ARMED",
		Tunnel: "UP", WebUI: "UP",
	}, panetest.Fresh()), 10)
	attention := panetest.Frame(t, c, r, fieldView(state.Field{
		Hero: state.FieldNeedsAttention, VM: "OFF", Capture: "FAILED",
		Tunnel: "DOWN", WebUI: "DOWN",
	}, panetest.Fresh()), 10)

	if panetest.Diff(active, attention) == 0 {
		t.Fatal("hero/state change invisible")
	}
	if !panetest.HasColor(active, panetest.Theme().Active, 6) {
		t.Fatal("capture hero not in active color")
	}
	if !panetest.HasColor(attention, panetest.Theme().Crit, 6) {
		t.Fatal("needs-attention hero not in crit color")
	}
	// Idle is rest, not a warning.
	idle := panetest.Frame(t, c, r, fieldView(state.Field{Hero: state.FieldIdle}, panetest.Fresh()), 10)
	if panetest.HasColor(idle, panetest.Theme().Warn, 6) || panetest.HasColor(idle, panetest.Theme().Crit, 6) {
		t.Fatal("idle hero carries an alarm color")
	}
}

func TestConsoleStaleDimsWithUndimmedLabel(t *testing.T) {
	sans, mono := panetest.Fonts(t)
	c := NewConsole("field", sans, mono)
	r := render.Rect{X: 0, Y: 0, W: 320, H: 220}
	m := state.Field{Hero: state.FieldIdle, VM: "ON"}
	live := panetest.Frame(t, c, r, fieldView(m, panetest.Fresh()), 10)
	stale := panetest.Frame(t, c, r, fieldView(m, panetest.Aged(90*time.Second)), 10)
	if panetest.Diff(live, stale) == 0 {
		t.Fatal("stale frame identical")
	}
	body := render.Rect{Y: c.TitleBottom(r), W: r.W, H: r.H - c.TitleBottom(r)}
	if panetest.MaxLumIn(stale, body) > 130 {
		t.Fatal("stale content not dimmed")
	}
	if !panetest.HasColor(stale, panetest.Theme().Warn, 3) {
		t.Fatal("undimmed stale label missing")
	}
}
