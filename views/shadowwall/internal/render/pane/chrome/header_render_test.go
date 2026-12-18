package chrome

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// A render job running a card speaks for it on the rail (core/control/queue/PLAN.md C.6,
// operator 2026-12-10): the tag is the executor's name, WORKER (top, in the theme's
// text), and the measure's place carries the model it runs — RENDER-MODEL-2, RENDER-MODEL — in the
// rate's face with the job's own unit, IT/S or S/IT, beside it. No number: the steps
// of steps are the queue pane's to name.
func TestHeaderShowsRenderModelAndRate(t *testing.T) {
	t.Parallel()
	view := state.View{Snapshot: &state.Snapshot{
		GPU: state.GPUStats{Cards: []state.GPUCard{{ID: "card-a"}, {ID: "card-b"}}},
		Hosts: state.HostRoster{Cards: []state.HostCard{
			{ID: "card-a", Render: true, Holder: "WORKER", Model: "RENDER-MODEL-2", TokPerSec: 3.4, HasPace: true, RateUnit: "s/it"},
			{ID: "card-b", Render: true, Holder: "WORKER", Model: "RENDER-MODEL", TokPerSec: 1.8, HasPace: true, RateUnit: "it/s"},
		}},
	}, Now: time.Unix(1_800_000_000, 0)}
	var out [3]headerThird
	composeThirds(view, "card-a", "card-b", &out)
	for i, w := range []struct {
		tag, word, unit string
	}{
		{"WORKER", "RENDER-MODEL-2", "S/IT"},
		{"WORKER", "RENDER-MODEL", "IT/S"},
	} {
		th := &out[i+1]
		if got := string(th.Tag()); got != w.tag {
			t.Errorf("third %d tag = %q, want %q", i+1, got, w.tag)
		}
		if got := string(th.Word()); got != w.word {
			t.Errorf("third %d word = %q, want %q", i+1, got, w.word)
		}
		if num, ok := th.Measure(); ok || !th.holder || string(th.Unit()) != w.unit {
			t.Errorf("third %d measure = %v,%v %q holder=%v, want the model word and %s", i+1, num, ok, th.Unit(), th.holder, w.unit)
		}
	}
	// Before its first progress report the render job has no unit, but the model
	// still names the work — never an em dash, never the LLM's tokens per second.
	view.Hosts.Cards[1].HasPace, view.Hosts.Cards[1].RateUnit = false, ""
	composeThirds(view, "card-a", "card-b", &out)
	if got := string(out[2].Word()); got != "RENDER-MODEL" || out[2].hasNum || string(out[2].Tag()) != "WORKER" {
		t.Errorf("no progress yet: tag %q measure %q,%v, want WORKER and the model word", out[2].Tag(), got, out[2].hasNum)
	}
}
