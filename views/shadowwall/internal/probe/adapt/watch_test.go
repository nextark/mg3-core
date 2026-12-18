package adapt

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/sentinelmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// An open incident is one red row naming its class and subject, however old
// it is (the sentinel closes an incident; the wall holds no age rule); none
// open is no row.
func TestAnOpenIncidentIsOneRedRowNamingClassAndSubject(t *testing.T) {
	t.Parallel()
	at := time.Unix(1794484905, 0)
	snap := sentinelmon.Snapshot{At: at, Incidents: []sentinelmon.Incident{
		{ID: "a1b2c3d4e5f60718", Class: "decoy_use", Host: "host-c", Subject: "FIRE|decoy D-2026-1001|client=", OpenedAt: at.Add(-3 * time.Minute).Unix()},
		{ID: "0718a1b2c3d4e5f6", Class: "thermal_critical", Host: "host-c", Subject: "gpu 0000:01:00.0 tlimit critical", OpenedAt: at.Add(-72 * time.Hour).Unix()},
	}}
	watch, rows := FromSentinel(snap)
	if watch.Open != 2 || len(rows) != 2 {
		t.Fatalf("watch %+v rows %+v", watch, rows)
	}
	r := rows[0]
	if r.Severity != state.SeverityBad || r.Headline != "WATCH DECOY USE" || r.Evidence[0] != "host-c · 3m · FIRE|decoy D-2026-1001|client=" {
		t.Fatalf("row %+v", r)
	}
	if rows[1].Headline != "WATCH THERMAL CRITICAL" || !strings.HasPrefix(rows[1].Evidence[0], "host-c · 3d") {
		t.Fatalf("a three-day-old open incident still stands: %+v", rows[1])
	}
	if watch, rows := FromSentinel(sentinelmon.Snapshot{At: at}); watch.Open != 0 || len(rows) != 0 {
		t.Fatalf("a quiet estate made rows: %+v %+v", watch, rows)
	}
}

func TestAnUnreadSentinelIsNamedNeverQuiet(t *testing.T) {
	t.Parallel()
	row := SentinelNotChecked(errors.New("sentinelmon: sentinel unreachable: connection refused"))
	if row.Severity != state.SeverityWarn || row.Headline != "WATCH NOT CHECKED" || !strings.Contains(row.Evidence[0], "connection refused") {
		t.Fatalf("row %+v", row)
	}
}

// The band leads with the most severe open incident, newest first within a severity,
// whatever order the door lists them (2026-11-17: a two-day-old warning led while two
// criticals were open); each row keeps its own severity.
func TestIncidentsLeadMostSevereThenNewest(t *testing.T) {
	t.Parallel()
	at := time.Unix(1794484905, 0)
	ago := func(h int) int64 { return at.Add(-time.Duration(h) * time.Hour).Unix() }
	snap := sentinelmon.Snapshot{At: at, Incidents: []sentinelmon.Incident{
		{Class: "lan_new_device", Host: "host-c", Subject: "w", Severity: "warning", OpenedAt: ago(48)},
		{Class: "honey_file_read", Host: "host-c", Subject: "c-old", Severity: "critical", OpenedAt: ago(30)},
		{Class: "unit_failed", Host: "host-c", Subject: "w-new", Severity: "warning", OpenedAt: ago(2)},
		{Class: "decoy_use", Host: "host-c", Subject: "c-new", Severity: "critical", OpenedAt: ago(1)},
	}}
	_, rows := FromSentinel(snap)
	var got []string
	for _, r := range rows {
		got = append(got, string(r.Severity)+" "+r.Evidence[0][strings.LastIndex(r.Evidence[0], " ")+1:])
	}
	want := []string{"bad c-new", "bad c-old", "warn w-new", "warn w"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if snap.Incidents[0].Subject != "w" {
		t.Fatal("the door's listing was reordered in place")
	}
}
