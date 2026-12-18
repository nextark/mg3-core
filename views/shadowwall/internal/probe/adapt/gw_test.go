package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromGWHeroPrecedence(t *testing.T) {
	t.Parallel()
	loaded := []gwmon.Entry{{Entry: "remote-slot-c", Profile: "model-c"}}
	running := gwmon.Row{Status: "running", Persona: "coder.q5"}
	queued := gwmon.Row{Status: "queued"}
	for _, tc := range []struct {
		name string
		snap gwmon.Snapshot
		want state.CommandHero
	}{
		{"running beats waiting", gwmon.Snapshot{Rows: []gwmon.Row{queued, running}, Reported: true, Entries: loaded}, state.CommandAnswering},
		{"a running row with no persona is still running", gwmon.Snapshot{Rows: []gwmon.Row{{Status: "running"}}}, state.CommandAnswering},
		{"waiting beats loaded", gwmon.Snapshot{Rows: []gwmon.Row{queued}, Reported: true, Entries: loaded}, state.CommandQueued},
		{"prepared counts as waiting", gwmon.Snapshot{Rows: []gwmon.Row{{Status: "prepared"}}}, state.CommandQueued},
		{"loaded only", gwmon.Snapshot{Reported: true, Entries: loaded}, state.CommandListening},
		{"reported nothing loaded", gwmon.Snapshot{Reported: true}, state.CommandOffline},
		{"never reported", gwmon.Snapshot{}, state.CommandOffline},
	} {
		if got := FromGW(tc.snap).Hero; got != tc.want {
			t.Errorf("%s: hero = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFromGWFacts(t *testing.T) {
	t.Parallel()
	got := FromGW(gwmon.Snapshot{
		Rows: []gwmon.Row{
			{Status: "running", Persona: "coder.q5", NamedModel: "model-a-q5"},
			{Status: "queued"}, {Status: "prepared"},
		},
		Reported:    true,
		Entries:     []gwmon.Entry{{Entry: "remote-slot-c", Profile: "model-c"}},
		Generations: []gwmon.Generation{{DecodeTPS: 47.6}, {DecodeTPS: 12}},
		AvgJobSecs:  100, AvgJobKnown: true,
	})
	if got.Persona != "coder.q5" || got.Model != "model-a-q5" || got.WaitingTurns != 2 {
		t.Errorf("row facts = %+v", got)
	}
	if got.PaceTokPerSec != 47.6 || got.AvgJobS != 100 || !got.AvgJobKnown || !got.BackendOnline {
		t.Errorf("measures = %+v", got)
	}
	// Idle: the model is what is loaded, deduplicated.
	idle := FromGW(gwmon.Snapshot{Reported: true, Entries: []gwmon.Entry{
		{Entry: "remote-slot-c", Profile: "model-c"},
		{Entry: "remote-slot-a", Profile: "model-b-q4"},
		{Entry: "card-GPU-1", Profile: "model-b-q4"},
	}})
	if idle.Model != "model-c \u00b7 model-b-q4" || idle.Persona != "" {
		t.Errorf("idle = %+v", idle)
	}
	// An average nobody measured stays unknown.
	if u := FromGW(gwmon.Snapshot{}); u.AvgJobKnown || u.AvgJobS != 0 {
		t.Errorf("unknown average = %+v", u)
	}
}

// Every measured generation rides along for the feed, newest first, with its finish
// time when the plane gave one and none when it did not.
func TestFromGWCarriesTheGenerations(t *testing.T) {
	t.Parallel()
	got := FromGW(gwmon.Snapshot{Generations: []gwmon.Generation{
		{JobID: "j2", Model: "model-a-q6", DecodeTPS: 60.1, GeneratedTokens: 312, FinishedTS: 1_800_000_000.5},
		{JobID: "j1", Model: "model-a-q6", DecodeTPS: 58, GeneratedTokens: 40},
	}})
	if len(got.Recent) != 2 {
		t.Fatalf("recent = %+v", got.Recent)
	}
	if g := got.Recent[0]; g.JobID != "j2" || g.Model != "model-a-q6" || g.Tokens != 312 || g.TPS != 60.1 ||
		g.At.UnixNano() != 1_800_000_000_500_000_000 {
		t.Errorf("newest = %+v", g)
	}
	if g := got.Recent[1]; !g.At.IsZero() || g.Tokens != 40 {
		t.Errorf("timeless = %+v", g)
	}
}
