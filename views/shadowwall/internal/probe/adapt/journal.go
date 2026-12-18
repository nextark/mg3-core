package adapt

import (
	"strconv"
	"strings"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/journalmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// MaxIncidentAlerts bounds the incident-derived alert rows (the old
// incident_alerts cap).
const MaxIncidentAlerts = 3

// incidentAlertMax is the old incident-alert message cap.
const incidentAlertMax = 180

// journalSeverity maps the collector's incident severity onto the schema.
//
//	journalmon.Severity   state.Severity
//	critical              bad
//	warning               warn
//	unknown / empty       warn (clamp)
func journalSeverity(s journalmon.Severity) state.Severity {
	switch s {
	case journalmon.SeverityCritical:
		return state.SeverityBad
	default:
		return state.SeverityWarn
	}
}

// incidentHeadline renders one incident row headline: display, with a
// repeat count suffix when duplicates were merged.
func incidentHeadline(display string, count int) string {
	if count > 1 {
		return display + " \u00d7" + strconv.Itoa(count)
	}
	return display
}

// unitAlert judges a failed unit by what it is. A timer's job or a oneshot has
// finished and will run again or wait for someone: amber. A long-running service
// that failed is down now: red. A unit systemd could not describe stays red: it
// is failed, and what kind is unknown.
func unitAlert(u journalmon.FailedUnit, at time.Time) state.Alert {
	stem := strings.TrimSuffix(u.Name, ".service")
	alert := state.Alert{Severity: state.SeverityBad, Headline: "FAIL " + stem}
	switch {
	case !u.Known:
		alert.Evidence = []string{"failed unit: " + u.Name}
	case u.Type == "oneshot" || u.TriggeredBy != "":
		alert.Severity = state.SeverityWarn
		alert.Evidence = []string{"job failed" + unitDetail(u, at)}
	default:
		alert.Evidence = []string{"service down" + unitDetail(u, at)}
	}
	return alert
}

// unitDetail is " · <result> · <age>", each part only when known. The headline
// already names the unit.
func unitDetail(u journalmon.FailedUnit, at time.Time) string {
	out := ""
	if u.Result != "" {
		out += " \u00b7 " + u.Result
	}
	if !u.FailedAt.IsZero() {
		out += " \u00b7 " + ageText(ageSeconds(at, u.FailedAt))
	}
	return out
}

// ageText renders seconds as compact relative time for a composed alert line.
func ageText(s float64) string {
	switch {
	case s < 60:
		return strconv.Itoa(int(s)) + "s"
	case s < 3600:
		return strconv.Itoa(int(s/60)) + "m"
	case s < 86400:
		return strconv.Itoa(int(s/3600)) + "h"
	}
	return strconv.Itoa(int(s/86400)) + "d"
}

// severityRank orders alert items worst-first (bad, warn, info).
func severityRank(s state.Severity) int {
	switch s {
	case state.SeverityBad:
		return 2
	case state.SeverityWarn:
		return 1
	default:
		return 0
	}
}

// FromJournal maps one journal/unit sample into domain "incidents" rows
// plus the derived alert band content.
//
// Incidents: one row per classified event (severity critical→bad,
// warning→warn), headline = display + " xN" for merged duplicates, AgeS
// relative to the collector's sample stamp (never a live clock), sorted by
// the old display precedence: bad before warn before info, newest first.
//
// Alerts (kept to the brief's sources — failed units + incident headlines):
//   - one item per failed unit, judged by its facts (unitAlert);
//   - up to 3 incident items (old incident_alerts cap): severity
//     critical→bad else warn, headline = display + " xN", evidence = the
//     incident's action line when present.
//
// Items are sorted worst-first (the alert band shows items[0] as the
// headline). Anomalies counts the derived items. Fulfillment feed errors
// come from FromFulfill and are merged by the wire layer, which should
// recompute Anomalies after merging.
func FromJournal(s journalmon.Snapshot) ([]state.Incident, state.Alerts) {
	incidents := make([]state.Incident, 0, len(s.Events))
	for _, ev := range s.Events {
		incidents = append(incidents, state.Incident{
			Severity: journalSeverity(ev.Severity),
			Headline: incidentHeadline(ev.Display, ev.Count),
			AgeS:     ageSeconds(s.At, ev.OccurredAt),
		})
	}
	sortIncidents(incidents)

	items := make([]state.Alert, 0, len(s.FailedUnits)+MaxIncidentAlerts)
	for _, unit := range s.FailedUnits {
		items = append(items, unitAlert(unit, s.At))
	}
	incidentAlerts := 0
	for _, ev := range s.Events {
		if incidentAlerts >= MaxIncidentAlerts {
			break
		}
		sev := journalSeverity(ev.Severity)
		head := incidentHeadline(ev.Display, ev.Count)
		if len(head) > incidentAlertMax {
			head = head[:incidentAlertMax]
		}
		var evidence []string
		if ev.Action != "" {
			evidence = []string{ev.Action}
		}
		items = append(items, state.Alert{Severity: sev, Headline: head, Evidence: evidence})
		incidentAlerts++
	}
	sortAlerts(items)

	alerts := state.Alerts{Items: items, Anomalies: len(items)}
	if len(items) == 0 {
		alerts.Items = nil
	}
	return incidents, alerts
}

// ageSeconds is the pure sample-stamp age: sample stamp minus occurrence,
// clamped at 0 (the mapper never reads a live clock).
func ageSeconds(at, occurred time.Time) float64 {
	age := at.Sub(occurred).Seconds()
	if age != age || age < 0 { // NaN or future occurrence -> 0
		return 0
	}
	return age
}

// sortIncidents applies the old display precedence: severity rank
// (bad > warn > info), then newest first; stable within ties.
func sortIncidents(rows []state.Incident) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && incidentLess(rows[j], rows[j-1]); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

func incidentLess(a, b state.Incident) bool {
	ra, rb := severityRank(a.Severity), severityRank(b.Severity)
	if ra != rb {
		return ra > rb
	}
	return a.AgeS < b.AgeS // smaller age = newer
}

// sortAlerts orders items worst-first, stable within a severity.
func sortAlerts(items []state.Alert) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && severityRank(items[j].Severity) > severityRank(items[j-1].Severity); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}
