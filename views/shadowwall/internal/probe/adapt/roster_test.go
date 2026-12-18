package adapt

import (
	"strings"
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/rostermon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromRosterStateClamp(t *testing.T) {
	cases := []struct {
		status rostermon.Status
		want   state.SessionState
	}{
		{rostermon.StatusWorking, state.SessionWorking},
		{rostermon.StatusDone, state.SessionDone},
		{rostermon.StatusIdle, state.SessionIdle},
		{rostermon.StatusBlocked, state.SessionBlocked},
		{rostermon.StatusUnknown, state.SessionUnknown},
		{"", state.SessionUnknown},
		{"fermenting", state.SessionUnknown},
	}
	for _, tc := range cases {
		got := FromRoster(rostermon.Snapshot{Agents: []rostermon.Agent{{Agent: "A", Status: tc.status}}})
		if got.Sessions[0].State != tc.want {
			t.Errorf("status %q: state = %q, want %q", tc.status, got.Sessions[0].State, tc.want)
		}
	}
}

func TestFromRosterNormal(t *testing.T) {
	got := FromRoster(rostermon.Snapshot{Agents: []rostermon.Agent{
		{Agent: "card-a-DEMO", Status: rostermon.StatusWorking, Session: "WALL-RECODE", Focused: true},
		{Agent: "MIMO-DEEP", Status: rostermon.StatusIdle, Session: "LEASE-REVIEW"},
	}})
	if len(got.Sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(got.Sessions))
	}
	s0 := got.Sessions[0]
	if s0.Agent != "card-a-DEMO" || s0.Session != "WALL-RECODE" {
		t.Errorf("labels not passed through: %+v", s0)
	}
	if s0.Focus != "FOCUSED" {
		t.Errorf("Focus = %q, want FOCUSED", s0.Focus)
	}
	if got.Sessions[1].Focus != "" {
		t.Errorf("unfocused session must have empty Focus, got %q", got.Sessions[1].Focus)
	}
}

func TestFromRosterEmptyValid(t *testing.T) {
	got := FromRoster(rostermon.Snapshot{})
	if len(got.Sessions) != 0 {
		t.Errorf("valid-empty roster must map to zero sessions, got %d", len(got.Sessions))
	}
	if got.Sessions != nil {
		t.Errorf("Sessions = %v, want nil (no placeholder rows)", got.Sessions)
	}
}

// Every session crosses, most urgent status first, newest change first
// within a status; the pane decides how many fit.
func TestFromRosterOrder(t *testing.T) {
	got := FromRoster(rostermon.Snapshot{Agents: []rostermon.Agent{
		{Agent: "DONE", Status: rostermon.StatusDone, Sequence: 90},
		{Agent: "OLD", Status: rostermon.StatusWorking, Sequence: 1},
		{Agent: "IDLE", Status: rostermon.StatusIdle, Sequence: 50},
		{Agent: "NEW", Status: rostermon.StatusWorking, Sequence: 9, Workspace: "MG3"},
		{Agent: "STUCK", Status: rostermon.StatusBlocked, Sequence: 2},
		{Agent: "WHAT", Status: rostermon.StatusUnknown, Sequence: 99},
		{Agent: "MORE", Status: rostermon.StatusIdle, Sequence: 4},
		{Agent: "LAST", Status: rostermon.StatusDone, Sequence: 3},
	}})
	var order []string
	for _, s := range got.Sessions {
		order = append(order, s.Agent)
	}
	want := "STUCK NEW OLD IDLE MORE DONE LAST WHAT"
	if strings.Join(order, " ") != want {
		t.Fatalf("order = %v, want %s", order, want)
	}
	if got.Sessions[1].Workspace != "MG3" {
		t.Errorf("workspace lost: %+v", got.Sessions[1])
	}
}
