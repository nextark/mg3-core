package arbiter

import (
	"strings"
	"testing"
	"time"
)

// managedLines returns the captured managed_claim lines.
func managedLines(lines *[]string) []string {
	var out []string
	for _, l := range *lines {
		if strings.HasPrefix(l, "managed_claim ") {
			out = append(out, l)
		}
	}
	return out
}

// One slot owner asks for several queued jobs in turn (2026-11-13 13:20-13:40:
// the card-1's slot alternated six jobs under one lease and every ask was a
// line). Each job's wait is its own: a run of identical refusals is one line
// per job, the grant ending a job's wait is one line naming that job, and a
// job whose claim lapsed starts a new wait.
func TestManagedClaimIsOneLinePerJobWait(t *testing.T) {
	t.Parallel()
	a, clk, lines, _, excluded_runtime, personaA := starvingHost(t)
	second := excluded_runtime
	second.JobID = "excluded_runtime-persona-m-2"

	for minute := 0; minute < 3; minute++ {
		profileSAsks(t, a, clk, excluded_runtime)
		if res := a.Acquire(second); res.State != refusalKindHostLock {
			t.Fatalf("the slot's second job = %q, want %q", res.State, refusalKindHostLock)
		}
		a.Renew(personaA)
	}
	got := managedLines(lines)
	if len(got) != 2 {
		t.Fatalf("two jobs asking in turn must be one line each, got:\n%s", strings.Join(got, "\n"))
	}
	wantFields(t, got[0], "owner=slot-card-2", "job=excluded_runtime-persona-m-1", "outcome="+refusalKindHostLock)
	wantFields(t, got[1], "owner=slot-card-2", "job=excluded_runtime-persona-m-2", "outcome="+refusalKindHostLock)

	// The second job stops asking: its claim lapses (refusal_fresh_secs 120 in
	// the fixture). A third job's first refusal is a line, and the second
	// job's next ask is a new wait.
	clk.advance(3 * time.Minute)
	a.Renew(personaA)
	third := excluded_runtime
	third.JobID = "excluded_runtime-persona-m-3"
	if res := a.Acquire(third); res.State != refusalKindHostLock {
		t.Fatalf("the slot's third job = %q, want %q", res.State, refusalKindHostLock)
	}
	if res := a.Acquire(second); res.State != refusalKindHostLock {
		t.Fatalf("the second job asking again = %q, want %q", res.State, refusalKindHostLock)
	}
	got = managedLines(lines)
	if len(got) != 4 {
		t.Fatalf("a new job and a lapsed job's new wait must be one line each, got:\n%s", strings.Join(got, "\n"))
	}
	wantFields(t, got[2], "job=excluded_runtime-persona-m-3")
	wantFields(t, got[3], "job=excluded_runtime-persona-m-2")
}
