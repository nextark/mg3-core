package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// The mock feeder must DRIFT: continuous counters move between ticks and
// hero states rotate over time (this is what the operator judges the
// living wall by).
func TestMockDriftsAndRotates(t *testing.T) {
	store := state.NewStore(nil)
	publishMock(store, "healthy", 0)
	a := store.View()
	publishMock(store, "healthy", 3)
	b := store.View()

	if a.System.CPUPct == b.System.CPUPct || a.System.Load1 == b.System.Load1 {
		t.Fatal("system values are frozen between ticks")
	}
	if a.GPU.Cards[0].TokPerSec == b.GPU.Cards[0].TokPerSec {
		t.Fatal("tok/s is frozen between ticks")
	}
	if a.GPU.Cards[0].UtilPct == b.GPU.Cards[0].UtilPct {
		t.Fatal("util is frozen between ticks")
	}
	if a.Command.PaceTokPerSec == b.Command.PaceTokPerSec {
		t.Fatal("pace is frozen between ticks")
	}

	// Hero states rotate on their own clocks.
	publishMock(store, "healthy", 40)
	c := store.View()
	if c.Desk.RegimePhase == a.Desk.RegimePhase {
		t.Fatalf("desk regime never rotated (still %s)", c.Desk.RegimePhase)
	}
	publishMock(store, "healthy", 60)
	d := store.View()
	if d.Field.Hero == a.Field.Hero {
		t.Fatalf("field hero never rotated (still %s)", d.Field.Hero)
	}

	// Incident/alert timeline: quiet windows differ from event windows.
	publishMock(store, "healthy", 3) // inside the [6,16) WARN window? no — 3 is quiet
	e := store.View()
	if len(e.Alerts.Items) != 0 {
		t.Fatal("tick 3 should be a quiet window")
	}
	publishMock(store, "healthy", 8) // WARN event window
	f := store.View()
	if len(f.Alerts.Items) == 0 {
		t.Fatal("tick 8 should carry a WARN alert")
	}
	if f.Alerts.Items[0].Severity != state.SeverityWarn {
		t.Fatalf("tick 8 severity = %s", f.Alerts.Items[0].Severity)
	}
	publishMock(store, "healthy", 33) // BAD event window
	g := store.View()
	if len(g.Alerts.Items) == 0 || g.Alerts.Items[0].Severity != state.SeverityBad {
		t.Fatal("tick 33 should carry a BAD alert")
	}
}

// The stale variant must age every domain (the operator sees dimmed
// panes with STALE labels, not a frozen healthy wall).
func TestMockStaleAgesDomains(t *testing.T) {
	var skew atomic.Int64
	base := time.Now()
	store := state.NewStore(func() time.Time { return base.Add(time.Duration(skew.Load()) * time.Second) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startMock(ctx, store, mockConfig{variant: "stale", skew: &skew})
	if skew.Load() != 90 {
		t.Fatalf("stale variant did not skew the clock: %d", skew.Load())
	}
	v := store.View()
	for _, d := range state.Domains {
		st := v.Status(v.Now, d)
		if st.Level != state.LevelBad {
			t.Fatalf("domain %s not BAD in stale mock: %+v", d, st)
		}
	}
}

// The healthy mock stages a natural FLOW window every ~40 s (answering
// episode) so the demo shows the FLOW scene without live personas.
func TestMockStagesFlowWindows(t *testing.T) {
	store := state.NewStore(nil)
	publishMock(store, "healthy", 5) // inside the answering episode
	v := store.View()
	if !flowQualifies(v) {
		t.Fatalf("tick 5 should stage FLOW: cmd=%s desk=%s", v.Command.Hero, v.Desk.Hero)
	}
	publishMock(store, "healthy", 30) // quiet stretch (listening + non-hunting desk)
	v = store.View()
	if flowQualifies(v) {
		t.Fatalf("tick 30 should be quiet: cmd=%s desk=%s", v.Command.Hero, v.Desk.Hero)
	}
	publishMock(store, "healthy", 45) // next episode (45 % 40 = 5 → answering)
	v = store.View()
	if !flowQualifies(v) {
		t.Fatalf("tick 45 should stage FLOW again: cmd=%s", v.Command.Hero)
	}
}

func flowQualifies(v state.View) bool {
	return v.Command.Hero == state.CommandAnswering || v.Command.Hero == state.CommandQueued
}
