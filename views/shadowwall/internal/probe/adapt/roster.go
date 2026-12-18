package adapt

import (
	"cmp"
	"slices"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/rostermon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// sessionState clamps the collector's status: anything unrecognised is unknown.
func sessionState(s rostermon.Status) state.SessionState {
	switch s {
	case rostermon.StatusWorking:
		return state.SessionWorking
	case rostermon.StatusBlocked:
		return state.SessionBlocked
	case rostermon.StatusIdle:
		return state.SessionIdle
	case rostermon.StatusDone:
		return state.SessionDone
	}
	return state.SessionUnknown
}

// statusRank is the roster's order: what needs the operator, then what is
// working, then what is resting.
func statusRank(s rostermon.Status) int {
	switch s {
	case rostermon.StatusBlocked:
		return 0
	case rostermon.StatusWorking:
		return 1
	case rostermon.StatusIdle:
		return 2
	case rostermon.StatusDone:
		return 3
	}
	return 4
}

// FromRoster maps one roster sample into domain "roster": every session, most
// urgent status first and newest state change first within a status (the pane
// draws what fits and counts the rest). Labels pass through (already
// sanitized by the collector); the focus flag becomes the short FOCUSED
// marker. A sample with no agents maps to a valid-empty roster.
func FromRoster(s rostermon.Snapshot) state.Roster {
	if len(s.Agents) == 0 {
		return state.Roster{Sessions: nil}
	}
	agents := slices.Clone(s.Agents)
	slices.SortStableFunc(agents, func(a, b rostermon.Agent) int {
		return cmp.Or(cmp.Compare(statusRank(a.Status), statusRank(b.Status)),
			cmp.Compare(b.Sequence, a.Sequence))
	})
	sessions := make([]state.RosterSession, 0, len(agents))
	for _, a := range agents {
		focus := ""
		if a.Focused {
			focus = "FOCUSED"
		}
		sessions = append(sessions, state.RosterSession{
			Key:       a.Key,
			Agent:     a.Agent,
			Workspace: a.Workspace,
			Session:   a.Session,
			State:     sessionState(a.Status),
			Focus:     focus,
		})
	}
	return state.Roster{Sessions: sessions}
}
