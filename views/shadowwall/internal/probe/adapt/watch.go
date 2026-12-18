package adapt

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/sentinelmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromSentinel maps one sentinel read into domain "watch" and the alert band:
// every incident the sentinel serves as open is one row naming its class and
// subject, in the incident's own severity (critical is red, warning amber, info
// plain), most severe first and newest first within a severity: the band leads with
// what matters most, whatever the door's listing order (2026-11-17: it led with a
// two-day-old warning while two criticals stood). An incident whose severity the
// wall does not know reads as critical: it is never understated. The sentinel ends
// an incident when its condition clears or the operator acknowledges it, so a row
// stands exactly while the incident is open: there is no age rule here. None open
// is no row.
func FromSentinel(s sentinelmon.Snapshot) (state.Watch, []state.Alert) {
	incs := slices.Clone(s.Incidents)
	slices.SortStableFunc(incs, func(a, b sentinelmon.Incident) int {
		if d := incidentRank(a.Severity) - incidentRank(b.Severity); d != 0 {
			return d
		}
		return cmp.Compare(b.OpenedAt, a.OpenedAt)
	})
	var rows []state.Alert
	for _, inc := range incs {
		opened := time.Unix(inc.OpenedAt, 0)
		rows = append(rows, state.Alert{
			Severity: incidentSeverity(inc.Severity),
			Headline: "WATCH " + strings.ToUpper(strings.ReplaceAll(inc.Class, "_", " ")),
			// Host and age first: a long subject is what the line's fit cuts.
			Evidence: []string{inc.Host + " · " + ageText(ageSeconds(s.At, opened)) + " · " + inc.Subject},
		})
	}
	return state.Watch{Open: len(rows)}, rows
}

// incidentSeverity is the wall's severity for a sentinel incident severity.
func incidentSeverity(s string) state.Severity {
	switch s {
	case "warning":
		return state.SeverityWarn
	case "info":
		return state.SeverityInfo
	}
	return state.SeverityBad
}

// incidentRank orders incident severities, most severe first.
func incidentRank(s string) int {
	switch incidentSeverity(s) {
	case state.SeverityBad:
		return 0
	case state.SeverityWarn:
		return 1
	}
	return 2
}

// SentinelNotChecked is the row a failed read adds: the wall cannot say
// Guard's tripwires are quiet when it could not ask, so it says so by name.
func SentinelNotChecked(err error) state.Alert {
	return state.Alert{
		Severity: state.SeverityWarn,
		Headline: "WATCH NOT CHECKED",
		Evidence: []string{err.Error()},
	}
}
