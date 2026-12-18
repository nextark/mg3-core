package adapt

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/journalmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

func TestFromJournalIncidents(t *testing.T) {
	at := time.Unix(1_700_000_100, 0)
	snap := journalmon.Snapshot{
		At: at,
		Events: []journalmon.Incident{
			{
				Severity: journalmon.SeverityWarning, Display: "HOST OOM",
				OccurredAt: at.Add(-10 * time.Second), Count: 3,
			},
			{
				Severity: journalmon.SeverityCritical, Display: "GPU LOST · XID 79",
				OccurredAt: at.Add(-60 * time.Second), Count: 1,
			},
			{
				Severity: journalmon.SeverityCritical, Display: "KERNEL PANIC",
				OccurredAt: at.Add(-5 * time.Second), Count: 1,
			},
		},
	}
	incidents, _ := FromJournal(snap)
	if len(incidents) != 3 {
		t.Fatalf("incidents = %d, want 3", len(incidents))
	}
	// Old display precedence: bad before warn; newest first within rank.
	if incidents[0].Headline != "KERNEL PANIC" || incidents[1].Headline != "GPU LOST · XID 79" || incidents[2].Headline != "HOST OOM ×3" {
		t.Errorf("bad display precedence: %q / %q / %q",
			incidents[0].Headline, incidents[1].Headline, incidents[2].Headline)
	}
	if incidents[0].Severity != state.SeverityBad || incidents[2].Severity != state.SeverityWarn {
		t.Errorf("severity mapping wrong: %+v", incidents)
	}
	// AgeS derives from the collector sample stamp, not a live clock.
	if incidents[2].AgeS != 10 {
		t.Errorf("AgeS = %v, want 10", incidents[2].AgeS)
	}
	if incidents[1].AgeS != 60 {
		t.Errorf("AgeS = %v, want 60", incidents[1].AgeS)
	}
}

func TestFromJournalSeverityClamp(t *testing.T) {
	snap := journalmon.Snapshot{
		At:     time.Unix(1_700_000_100, 0),
		Events: []journalmon.Incident{{Severity: "catastrophic", Display: "X", OccurredAt: time.Unix(1_700_000_000, 0)}},
	}
	incidents, _ := FromJournal(snap)
	if incidents[0].Severity != state.SeverityWarn {
		t.Errorf("unknown severity = %q, want warn (clamp)", incidents[0].Severity)
	}
}

func TestFromJournalFutureOccurrenceClamped(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	snap := journalmon.Snapshot{
		At:     at,
		Events: []journalmon.Incident{{Severity: journalmon.SeverityWarning, Display: "X", OccurredAt: at.Add(time.Hour)}},
	}
	incidents, _ := FromJournal(snap)
	if incidents[0].AgeS != 0 {
		t.Errorf("AgeS = %v, want 0 (future occurrence clamped)", incidents[0].AgeS)
	}
}

// A failed unit is judged by what systemd says it is, never by its name.
func TestFromJournalUnitsByFacts(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_700_000_000, 0)
	_, alerts := FromJournal(journalmon.Snapshot{
		At: at,
		FailedUnits: []journalmon.FailedUnit{
			{Name: "digest.service", Known: true, Type: "oneshot", Result: "exit-code", TriggeredBy: "digest.timer", FailedAt: at.Add(-40 * time.Minute)},
			{Name: "rules.service", Known: true, Type: "oneshot", Result: "exit-code", FailedAt: at.Add(-90 * time.Second)},
			{Name: "timed.service", Known: true, Type: "exec", Result: "timeout", TriggeredBy: "timed.timer"},
			{Name: "worker.service", Known: true, Type: "simple", Result: "signal", FailedAt: at.Add(-3 * time.Hour)},
			{Name: "mystery.service"},
		},
	})
	if len(alerts.Items) != 5 || alerts.Anomalies != 5 {
		t.Fatalf("alerts = %+v", alerts)
	}
	want := map[string]struct {
		sev state.Severity
		ev  string
	}{
		"FAIL worker":  {state.SeverityBad, "service down \u00b7 signal \u00b7 3h"},
		"FAIL mystery": {state.SeverityBad, "failed unit: mystery.service"},
		"FAIL digest":  {state.SeverityWarn, "job failed \u00b7 exit-code \u00b7 40m"},
		"FAIL rules":   {state.SeverityWarn, "job failed \u00b7 exit-code \u00b7 1m"},
		"FAIL timed":   {state.SeverityWarn, "job failed \u00b7 timeout"},
	}
	for _, it := range alerts.Items {
		w, ok := want[it.Headline]
		if !ok || it.Severity != w.sev || len(it.Evidence) != 1 || it.Evidence[0] != w.ev {
			t.Errorf("item %+v, want %+v", it, w)
		}
	}
	if alerts.Items[0].Severity != state.SeverityBad || alerts.Items[1].Severity != state.SeverityBad {
		t.Errorf("worst must lead the band: %+v", alerts.Items)
	}
}

func TestFromJournalIncidentAlerts(t *testing.T) {
	at := time.Unix(1_700_000_100, 0)
	snap := journalmon.Snapshot{
		At: at,
		Events: []journalmon.Incident{
			{Severity: journalmon.SeverityCritical, Display: "KERNEL PANIC", OccurredAt: at, Count: 2, Action: "CHECK PREVIOUS BOOT JOURNAL"},
			{Severity: journalmon.SeverityWarning, Display: "HOST OOM", OccurredAt: at, Count: 1, Action: "CHECK OOM WATCHER"},
			{Severity: journalmon.SeverityWarning, Display: "GPU XID 63", OccurredAt: at, Count: 1},
			{Severity: journalmon.SeverityWarning, Display: "STORAGE I/O FAILURE", OccurredAt: at, Count: 1},
		},
	}
	_, alerts := FromJournal(snap)
	// One failed-unit item per unit + up to 3 incident items (old cap).
	if len(alerts.Items) != 3 {
		t.Fatalf("items = %d, want 3 (incident alert cap)", len(alerts.Items))
	}
	first := alerts.Items[0]
	if first.Severity != state.SeverityBad || first.Headline != "KERNEL PANIC ×2" {
		t.Errorf("items[0] = %+v, want bad KERNEL PANIC ×2", first)
	}
	if len(first.Evidence) != 1 || first.Evidence[0] != "CHECK PREVIOUS BOOT JOURNAL" {
		t.Errorf("action evidence wrong: %v", first.Evidence)
	}
	// Stable worst-first: bad item leads, warns follow in event order.
	if alerts.Items[1].Headline != "HOST OOM" || alerts.Items[2].Headline != "GPU XID 63" {
		t.Errorf("warn ordering wrong: %q / %q", alerts.Items[1].Headline, alerts.Items[2].Headline)
	}
	if alerts.Items[2].Evidence != nil {
		t.Errorf("incident without action must have nil evidence: %v", alerts.Items[2].Evidence)
	}
}

func TestFromJournalAlertPrecedenceMixed(t *testing.T) {
	at := time.Unix(1_700_000_100, 0)
	snap := journalmon.Snapshot{
		At: at,
		FailedUnits: []journalmon.FailedUnit{
			{Name: "job.service", Known: true, Type: "oneshot"},
			{Name: "mg3-worker.service", Known: true, Type: "simple"},
		},
		Events: []journalmon.Incident{
			{Severity: journalmon.SeverityWarning, Display: "HOST OOM", OccurredAt: at},
		},
	}
	_, alerts := FromJournal(snap)
	wantOrder := []state.Severity{state.SeverityBad, state.SeverityWarn, state.SeverityWarn}
	if len(alerts.Items) != 3 {
		t.Fatalf("items = %d, want 3 (2 units + 1 incident)", len(alerts.Items))
	}
	for i, want := range wantOrder {
		if alerts.Items[i].Severity != want {
			t.Errorf("items[%d].Severity = %q, want %q", i, alerts.Items[i].Severity, want)
		}
	}
}

func TestFromJournalEmptyValid(t *testing.T) {
	incidents, alerts := FromJournal(journalmon.Snapshot{At: time.Unix(1_700_000_000, 0)})
	if len(incidents) != 0 {
		t.Errorf("incidents = %d, want 0", len(incidents))
	}
	if len(alerts.Items) != 0 || alerts.Anomalies != 0 {
		t.Errorf("valid-empty sample must map to empty alerts: %+v", alerts)
	}
}
