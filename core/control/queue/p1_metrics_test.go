package queue

// The P1 rotation decision tallies (CORE_REQUESTS 2026-12-10 L318 — the
// operator: "where are my grace and fairness counters?"): the queue's own
// journal replacement. Each of the five tallied outcomes (continue, tool_gap,
// cross_ready, due, rotate) increments its entry's counter exactly once per
// decision — including the decisions the 30 s trace suppression hides; an
// entry that goes quiet past the 1 h live-mark bound loses its whole
// sub-map; the metrics read reports them per entry beside the
// p1_decisions_since control-start stamp.

import (
	"testing"
	"time"
)

// decisionWindow is the band window the decisions below read (a candidate is
// due once it has waited it).
const decisionWindow = 300.0

// decisionHarness arms one p1Turns with a controlled clock: the tallies' since
// stamp is the construction time.
func decisionHarness(t *testing.T) (*p1Turns, float64) {
	t.Helper()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	now := float64(clk.Now().Unix())
	return newP1TurnsSince(true, now), now
}

// stampActivity gives the entry a P1 activity mark at `at` (an accept stamps
// the live mark and the entry's most-recent-activity anchor).
func stampActivity(p *p1Turns, entry string, at float64) {
	p.accept(Job{JobID: "act-" + entry, Priority: 1, ExecutedEntry: entry, SessionID: "ses-act", QueuedAt: at}, at, "rt.a", 0)
}

// planAt drives chooseP1 + the tally site + the trace gate exactly as planP1
// does for one entry: the real decision path's tail — the outcome is counted
// whether or not the trace suppresses it.
func planAt(t *testing.T, p *p1Turns, entry string, cs []p1Candidate, t1 p1Turn, loaded string, now, crossGrace float64) (string, string) {
	t.Helper()
	winner, why := chooseP1(cs, t1, p.entryState(entry, now), loaded, now, decisionWindow, crossGrace, false)
	p.noteDecision(entry, why, now)
	p.shouldTrace(entry, winner, why, now)
	return winner, why
}

// oneOutcome arms a fresh entry (the setup stamps whatever activity the
// outcome needs), drives ONE decision and asserts the decision's outcome AND
// that its counter incremented exactly once (no other outcome counted).
func oneOutcome(t *testing.T, setup func(p *p1Turns, now float64) (cs []p1Candidate, t1 p1Turn, wantWinner, wantWhy, wantTally string)) {
	t.Helper()
	p, now := decisionHarness(t)
	const entry = "GPU-A"
	cs, t1, wantWinner, wantWhy, wantTally := setup(p, now)
	winner, why := planAt(t, p, entry, cs, t1, "rt.a", now, 60.0)
	if winner != wantWinner || why != wantWhy {
		t.Fatalf("decision = %q/%q, want %q/%q", winner, why, wantWinner, wantWhy)
	}
	all := p.decisionTallies(entry, now)
	if all[wantTally] != 1 || len(all) != 1 {
		t.Fatalf("tally = %v, want {%s:1} and nothing else", all, wantTally)
	}
}

// TestP1DecisionTalliesCountEveryOutcome: each of the five outcomes increments
// its entry's counter exactly once, driven through the real chooseP1 decision
// (the row's vocabulary). Each scenario arms the branch's exact conditions:
// protected owner + own follow-up (continue); protected owner in its tool gap
// with no own job (tool_gap); a different-runtime candidate held over the
// entry's in-grace activity (cross_ready); a candidate that waited its window
// (due); a free same-runtime rotation (rotate).
func TestP1DecisionTalliesCountEveryOutcome(t *testing.T) {
	t.Parallel()

	// continue: the tracked owner's own follow-up wins the entry (protected,
	// own.queued within the owner's 20 s tool gap).
	oneOutcome(t, func(p *p1Turns, now float64) ([]p1Candidate, p1Turn, string, string, string) {
		stampActivity(p, "GPU-A", now)
		return []p1Candidate{{job: "own", owner: "A", runtime: "rt.a", queued: now - 5}},
			p1Turn{owner: "A", runtime: "rt.a", start: now - 10, end: now - 5, tool: true},
			"own", "continue", "continue"
	})

	// tool_gap: the owner's tool turn ended 5 s ago inside the 20 s gap and
	// the owner has no queued job — the entry waits the gap.
	oneOutcome(t, func(p *p1Turns, now float64) ([]p1Candidate, p1Turn, string, string, string) {
		stampActivity(p, "GPU-A", now)
		return []p1Candidate{{job: "f1", owner: "B", runtime: "rt.a", queued: now - 1}},
			p1Turn{owner: "A", runtime: "rt.a", start: now - 30, end: now - 5, tool: true},
			"", "tool_gap", "tool_gap"
	})

	// cross_ready: a DIFFERENT-runtime candidate is held over the entry's
	// in-grace P1 activity. The incumbent's turn is NOT protected (started
	// 400 s ago, past the window) so no earlier branch fires; the entry's
	// activity ended 30 s ago (live false) — inside the 60 s reload-cost
	// grace — so the cross hold is the only hold left.
	oneOutcome(t, func(p *p1Turns, now float64) ([]p1Candidate, p1Turn, string, string, string) {
		occ := Job{JobID: "occ", Priority: 1, ExecutedEntry: "GPU-A", SessionID: "ses-occ", QueuedAt: now - 40}
		p.accept(occ, now-40, "rt.a", 0)
		p.end(occ, now-30) // live mark released; the anchor sits 30 s old
		return []p1Candidate{{job: "x1", owner: "C", runtime: "rt.b", queued: now - 1}},
			p1Turn{owner: "A", runtime: "rt.a", start: now - 400, end: now - 350, tool: true},
			"", "cross_ready", "cross_ready"
	})

	// due: the candidate has waited its band window and rotates over the
	// incumbent (same runtime — the cross hold never holds it; a different
	// owner so the owner's own paths do not read).
	oneOutcome(t, func(p *p1Turns, now float64) ([]p1Candidate, p1Turn, string, string, string) {
		stampActivity(p, "GPU-A", now)
		return []p1Candidate{{job: "d1", owner: "C", runtime: "rt.a", queued: now - decisionWindow}},
			p1Turn{owner: "A", runtime: "rt.a", start: now - 400, end: now - 350, tool: true},
			"d1", "due", "due"
	})

	// rotate: a free rotation over the incumbent (same runtime, not due, the
	// owner unprotected — the rotate branch).
	oneOutcome(t, func(p *p1Turns, now float64) ([]p1Candidate, p1Turn, string, string, string) {
		stampActivity(p, "GPU-A", now)
		return []p1Candidate{{job: "r1", owner: "D", runtime: "rt.a", queued: now - 1}},
			p1Turn{owner: "A", runtime: "rt.a", start: now - 400, end: now - 350, tool: true},
			"r1", "rotate", "rotate"
	})

	// The trace suppression does not suppress the tally: the SAME decision
	// taken twice within the 30 s trace window — the trace shows the first
	// and suppresses the second, the tally counts BOTH (the counter is the
	// journal's replacement for grep-and-count).
	p, now := decisionHarness(t)
	const entry = "GPU-A"
	stampActivity(p, entry, now)
	t1 := p1Turn{owner: "A", runtime: "rt.a", start: now - 400, end: now - 350, tool: true}
	cs := []p1Candidate{{job: "r1", owner: "D", runtime: "rt.a", queued: now - 1}}
	winner, why := planAt(t, p, entry, cs, t1, "rt.a", now, 60.0)
	if winner != "r1" || why != "rotate" {
		t.Fatalf("rotation = %q/%q, want r1/rotate", winner, why)
	}
	winner, why = planAt(t, p, entry, cs, t1, "rt.a", now, 60.0)
	if winner != "r1" || why != "rotate" {
		t.Fatalf("repeat rotation = %q/%q, want r1/rotate", winner, why)
	}
	if p.shouldTrace(entry, "r1", "rotate", now) {
		t.Fatalf("identical decision within 30 s not trace-suppressed — harness broken")
	}
	if got := p.decisionTallies(entry, now)["rotate"]; got != 2 {
		t.Fatalf("rotate tally = %d, want 2 (a suppressed trace still counts)", got)
	}

	// A plan-level reason is NOT tallied (family, uncontended, empty — the
	// row's vocabulary is the five outcomes exactly).
	p.noteDecision(entry, "family", now)
	p.noteDecision(entry, "uncontended", now)
	p.noteDecision(entry, "empty", now)
	if all := p.decisionTallies(entry, now); len(all) != 1 || all["rotate"] != 2 {
		t.Fatalf("tally = %v, want only {rotate:2} (plan-level reasons are not tallied)", all)
	}
}

// TestP1DecisionTalliesPruneAtTheLiveMarkBound: an entry that goes quiet past
// the 1 h live-mark bound — no activity at all within the hour — reads nil on
// the tally read and its whole outcome sub-map drops (the same bound the
// entry state prunes at); the decisionsSince stamp is untouched.
func TestP1DecisionTalliesPruneAtTheLiveMarkBound(t *testing.T) {
	t.Parallel()
	p, now := decisionHarness(t)
	const entry = "GPU-A"

	stampActivity(p, entry, now-10)
	p.noteDecision(entry, "continue", now)
	if got := p.decisionTallies(entry, now)["continue"]; got != 1 {
		t.Fatalf("continue tally = %d, want 1 before the prune", got)
	}

	// Past the bound with NO activity: the entry's marks are all older than
	// the hour; the tally read drops the sub-map.
	later := now + 3601
	if got := p.decisionTallies(entry, later); got != nil {
		t.Fatalf("tally after the bound = %v, want nil (the sub-map dropped)", got)
	}
	if p.decisionsSince != now {
		t.Fatalf("decisionsSince = %g, want %g (the control start, untouched by the prune)", p.decisionsSince, now)
	}
}

// TestP1DecisionSinceIsTheControlStart: the queue built with a known clock
// stamps the tallies' since with that construction time, and the metrics read
// reports the stamp and the per-entry tallies.
func TestP1DecisionSinceIsTheControlStart(t *testing.T) {
	t.Parallel()
	clk := NewFakeClock(time.Unix(1_730_000_000, 0))
	reg := fixtureRegistry(t)
	q := newFromStore(reg, newTempStore(t, "p1metrics-since"), Options{Clock: clk, P1Turns: true})
	t.Cleanup(func() { _ = q.Close() })
	if q.order.p1.decisionsSince != float64(clk.Now().Unix()) {
		t.Fatalf("decisionsSince = %g, want %g (the control start)", q.order.p1.decisionsSince, float64(clk.Now().Unix()))
	}
	m, err := q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if m.P1DecisionsSince != float64(clk.Now().Unix()) {
		t.Fatalf("metrics P1DecisionsSince = %g, want %g", m.P1DecisionsSince, float64(clk.Now().Unix()))
	}
	// The entry's tally rides the metrics read: the fixture registry's first
	// declared entry (a card) appears on the read.
	var entry string
	for _, e := range m.Entries {
		if entry == "" {
			entry = e.Entry
		}
	}
	if entry == "" {
		t.Fatalf("entries = %+v, want at least one", m.Entries)
	}
	q.order.p1.noteDecision(entry, "rotate", float64(clk.Now().Unix()))
	m, err = q.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	found := false
	for _, e := range m.Entries {
		if e.Entry == entry {
			found = true
			if e.P1Decisions["rotate"] != 1 {
				t.Fatalf("%s tally on the metrics read = %v, want rotate:1", entry, e.P1Decisions)
			}
		}
	}
	if !found {
		t.Fatalf("entries = %+v, want %s", m.Entries, entry)
	}
}