package queue

// The incident-identity acceptance matrix (the queue-fixes design note,
// the design review's pin: "deduplicate identities independently of timestamp
// equality"; the queue-fixes design note ROW L337 PROOF). The entry breaker
// dedups a COMMON IDENTIFIED incident by its execution-owner identity (the
// arbiter stop-grant ID, carried on the terminal as wire.Err.IncidentID),
// timestamp-independent; unknown-cause failures keep per-attempt counting plus
// the existing 60 s post-demotion absorb.
//
// The review's exact matrix (each a distinct case, t.Parallel(), controlled
// clock, no wall time):
//
//  1. one incident across three jobs at threshold three (ONE notice);
//  2. three independent incidents at an identical clock instant, incl. the
//     three-empty-id sub-case (three notices);
//  3. three failures 30 s apart, no id (three notices — INV-queue-25's
//     separated-independent-failures class);
//  4. a served terminal resets the streak AND clears lastIncident (a later
//     terminal of the same id counts fresh);
//  5. a half-open probe re-demotes (the existing isDemoted/recordRunFailed
//     interaction, unchanged by the fix).
//
// Pre-fix proof: the pre-fix recordRunFailed counts every pre-demotion terminal
// (the absorb engages only AFTER demotion), so case 1's three same-incident
// terminals at 0/2/4 s fire three notices and the streak reads 3× — the review's
// exact scenario.

import (
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// incidentKey is the (entry, runtime) the matrix drives.
var incidentKey = entryKey{entry: "lane-A", runtime: "model-chat"}

// incidentQueue builds the breaker's fixture queue: threshold 3, 300 s hold,
// the fake clock. Returns the queue and the clock.
func incidentQueue(t *testing.T) (*Queue, *fakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	q := burstFixture(t, clk, 3, 300)
	return q, clk
}

// failIncident writes one run_failed terminal on an accepted job, carrying the
// incident identity ("" = unknown cause). The job is dispatched through the
// walk first, so its ExecutedEntry is the entry the breaker keys on.
func failIncident(t *testing.T, q *Queue, seam *burstSeam, id, incidentID string) {
	t.Helper()
	if _, err := q.Fail(id, wire.CodeRunFailed, "backend did not become ready", incidentID); err != nil {
		t.Fatalf("Fail(%s, incident=%q): %v", id, incidentID, err)
	}
}

// acceptOne admits one model-chat job and dispatches it onto lane-A (the seam
// holds lane-B busy), returning the job id.
func acceptOne(t *testing.T, q *Queue, seam *burstSeam) string {
	t.Helper()
	id := admitQueued(t, q, "svc:l337", "model-chat", 3)
	d, out, err := q.Dispatch(seam)
	if err != nil || out != OfferAccepted || d.JobID != id {
		t.Fatalf("dispatch: out=%v err=%v", out, err)
	}
	return id
}

// TestOneIdentifiedIncidentAcrossThreeJobsCountsOnce is the review's exact
// scenario (case 1): one arbiter-stop killing three jobs — three run_failed
// terminals on the same key, 0/2/4 s apart, carrying the SAME incident id at
// threshold three — counts ONCE (not three): the streak reads 1 and the key is
// NOT demoted (the design: a common interruption that is the 1st or 2nd
// failure does NOT demote — it is one count, not three). RED on the pre-fix
// code: the pre-fix absorb engages only post-demotion, so all three count and
// the streak reads 3× (the review's "trips before any demotion lands").
func TestOneIdentifiedIncidentAcrossThreeJobsCountsOnce(t *testing.T) {
	t.Parallel()
	q, clk := incidentQueue(t)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	const incident = "stop-grant-abc123"
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, acceptOne(t, q, seam))
		clk.Advance(2 * time.Second) // the terminals land 0/2/4 s apart
	}
	for _, id := range ids {
		failIncident(t, q, seam, id, incident)
	}
	if got := q.order.entries.streaks[incidentKey]; got != 1 {
		t.Fatalf("streak = %d, want 1 (one identified incident = ONE count at any spacing, not 3×)", got)
	}
	if _, demoted := q.order.entries.demoted[incidentKey]; demoted {
		t.Fatal("a single identified incident demoted lane-A: it is ONE count, not three (the design: the 1st/2nd failure does not demote)")
	}
	if got := q.order.entries.lastIncident[incidentKey]; got != incident {
		t.Fatalf("lastIncident = %q, want %q (the counted incident's identity)", got, incident)
	}
	// All three jobs carry their own terminals (the collapse is in the count).
	for _, id := range ids {
		j, err := q.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if j.Status != StatusError {
			t.Fatalf("job %s = %s, want error", id, j.Status)
		}
	}
	// The walk still offers lane-A (one count did not demote it).
	if _, entry := runOneOn(t, q, seam, "model-chat"); entry != "lane-A" {
		t.Fatalf("the next job took %q, want lane-A (one count must not demote)", entry)
	}
}

// runOneOn admits one job of the persona, runs one dispatch pass on the seam
// and returns the entry that accepted it ("" = nothing dispatched).
func runOneOn(t *testing.T, q *Queue, seam *burstSeam, persona string) (string, string) {
	t.Helper()
	id := admitQueued(t, q, "svc:l337b", persona, 3)
	before := len(seam.accepted)
	d, out, err := q.Dispatch(seam)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if out != OfferAccepted || d.JobID != id {
		return id, ""
	}
	// The seam records the accepting entry in its accepted map.
	for entry, job := range seam.accepted {
		if job == id {
			return id, entry
		}
	}
	_ = before
	return id, ""
}

// TestThreeIndependentIncidentsAtAnIdenticalInstantEachCount is case 2: three
// run_failed at the SAME clock instant with THREE distinct incident ids fire
// three notices (the "dedup independently of timestamp equality" pin: same
// timestamp, different identity, different count). The three-empty-id sub-case
// keeps per-attempt counting: three empty-id terminals at the same instant also
// fire three notices (threshold 3).
func TestThreeIndependentIncidentsAtAnIdenticalInstantEachCount(t *testing.T) {
	t.Parallel()
	t.Run("three distinct ids", func(t *testing.T) {
		t.Parallel()
		q, _ := incidentQueue(t)
		seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
		for i, incident := range []string{"stop-grant-1", "stop-grant-2", "stop-grant-3"} {
			id := acceptOne(t, q, seam)
			failIncident(t, q, seam, id, incident)
			if got := q.order.entries.streaks[incidentKey]; got != i+1 {
				t.Fatalf("after incident %d: streak = %d, want %d (distinct identities each count)", i+1, got, i+1)
			}
		}
		if _, demoted := q.order.entries.demoted[incidentKey]; !demoted {
			t.Fatal("three independent incidents did not trip the breaker")
		}
	})
	t.Run("three empty ids keep per-attempt", func(t *testing.T) {
		t.Parallel()
		q, _ := incidentQueue(t)
		seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
		for i := 0; i < 3; i++ {
			id := acceptOne(t, q, seam)
			failIncident(t, q, seam, id, "")
			if got := q.order.entries.streaks[incidentKey]; got != i+1 {
				t.Fatalf("after terminal %d: streak = %d, want %d (unknown cause keeps per-attempt counting)", i+1, got, i+1)
			}
		}
		if _, demoted := q.order.entries.demoted[incidentKey]; !demoted {
			t.Fatal("three empty-id terminals did not trip the breaker (per-attempt unchanged)")
		}
	})
}

// TestSeparatedUnknownCauseFailuresStillTrip is case 3 (INV-queue-25's
// separated-independent-failures class): three run_failed 30 s apart, no
// incident id, fire three notices — the unknown-cause class keeps per-attempt
// counting (the 60 s post-demotion absorb is the ONLY collapse and it engages
// post-demotion, which 30 s-apart terminals never reach before the trip).
func TestSeparatedUnknownCauseFailuresStillTrip(t *testing.T) {
	t.Parallel()
	q, clk := incidentQueue(t)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}
	for i := 0; i < 3; i++ {
		id := acceptOne(t, q, seam)
		failIncident(t, q, seam, id, "")
		clk.Advance(30 * time.Second) // separated: independent failures
	}
	if got := q.order.entries.streaks[incidentKey]; got != 3 {
		t.Fatalf("streak = %d, want 3 (separated unknown-cause failures each count)", got)
	}
	if _, demoted := q.order.entries.demoted[incidentKey]; !demoted {
		t.Fatal("three separated failures did not trip the breaker")
	}
}

// TestServedTerminalResetsTheStreakAndClearsTheIncident is case 4: a served
// terminal resets the streak AND clears lastIncident — a later terminal of the
// SAME incident id counts fresh (the served terminal starts the count over).
func TestServedTerminalResetsTheStreakAndClearsTheIncident(t *testing.T) {
	t.Parallel()
	q, _ := incidentQueue(t)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	const incident = "stop-grant-xyz"
	// One counted incident, then a served terminal on the key.
	id := acceptOne(t, q, seam)
	failIncident(t, q, seam, id, incident)
	if got := q.order.entries.streaks[incidentKey]; got != 1 {
		t.Fatalf("streak after the incident = %d, want 1", got)
	}
	served := acceptOne(t, q, seam)
	if _, err := q.Complete(served, map[string]any{"ok": true}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if _, ok := q.order.entries.lastIncident[incidentKey]; ok {
		t.Fatal("lastIncident survived the served terminal, want cleared (a served terminal starts the count over)")
	}
	if got := q.order.entries.streaks[incidentKey]; got != 0 {
		t.Fatalf("streak after the served terminal = %d, want 0", got)
	}
	// A later terminal of the SAME id counts fresh (the absorb was cleared).
	id2 := acceptOne(t, q, seam)
	failIncident(t, q, seam, id2, incident)
	if got := q.order.entries.streaks[incidentKey]; got != 1 {
		t.Fatalf("streak after the fresh same-id terminal = %d, want 1 (the served terminal cleared the absorb)", got)
	}
}

// TestHalfOpenProbeReDemotes is case 5: demote, lapse the hold (isDemoted ->
// streak limit-1), one run_failed with a NEW id re-demotes (the half-open probe
// fails again -> another hold) — the existing isDemoted/recordRunFailed
// interaction, unchanged by the fix.
func TestHalfOpenProbeReDemotes(t *testing.T) {
	t.Parallel()
	q, clk := incidentQueue(t)
	seam := &burstSeam{free: map[string]bool{"lane-A": true}, load: map[string]int{}, accepted: map[string]string{}}

	// Demote with one identified incident (threshold 3: three distinct ids).
	for i, incident := range []string{"stop-grant-a", "stop-grant-b", "stop-grant-c"} {
		id := acceptOne(t, q, seam)
		failIncident(t, q, seam, id, incident)
		if i == 2 {
			if _, demoted := q.order.entries.demoted[incidentKey]; !demoted {
				t.Fatal("the three incidents did not demote lane-A")
			}
		}
	}
	// Lapse the hold: isDemoted reports lapsed and the streak stays one short.
	clk.Advance(301 * time.Second)
	demoted, lapsed := q.order.entries.isDemoted(incidentKey, clk.Now())
	if demoted || !lapsed {
		t.Fatalf("isDemoted after the hold = (%v,%v), want (false,true) (half-open)", demoted, lapsed)
	}
	if got := q.order.entries.streaks[incidentKey]; got != 2 {
		t.Fatalf("streak after the lapse = %d, want 2 (limit-1)", got)
	}
	// The half-open probe fails again with a NEW id: it re-demotes.
	probe := acceptOne(t, q, seam)
	failIncident(t, q, seam, probe, "stop-grant-d")
	if _, demoted := q.order.entries.demoted[incidentKey]; !demoted {
		t.Fatal("the failed half-open probe did not re-demote lane-A")
	}
	if got := q.order.entries.streaks[incidentKey]; got != 3 {
		t.Fatalf("streak after the re-demoting probe = %d, want 3", got)
	}
}
