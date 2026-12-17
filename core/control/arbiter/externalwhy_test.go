package arbiter

// The external_claim line names every refusal (e99fbf1 did it for
// managed_claim): a Persona-A claim answered the bare state "busy" by the flip
// cool-off or the flip hold logged why=- until 2026-11-17.

import (
	"strings"
	"testing"
	"time"
)

func externalLines(lines *[]string) []string {
	var out []string
	for _, l := range *lines {
		if strings.HasPrefix(l, "external_claim ") {
			out = append(out, l)
		}
	}
	return out
}

func TestAnExternalRefusalNamesItself(t *testing.T) {
	t.Parallel()
	t.Run("the flip cool-off", func(t *testing.T) {
		t.Parallel()
		a, clk := cooloffCard(t)
		lines := traced(a)
		clk.advance(5 * time.Second)
		externalWaits(t, a)
		got := externalLines(lines)
		if len(got) != 1 || !strings.Contains(got[0], ` outcome=busy `) || !strings.Contains(got[0], ` why="flip cool-off: `) {
			t.Fatalf("one external_claim line naming the cool-off, got:\n%s", strings.Join(got, "\n"))
		}
	})
	t.Run("the flip hold", func(t *testing.T) {
		t.Parallel()
		// An equal resident claim that wins the tie (past the starvation
		// bound) inside the hold: the external flip is the instructed busy.
		a, clk := newArbWithBandWaits(t, r2BandWaits)
		a.SetCoderTurnReporter(func(string) bool { return false })
		a.armResident(fixtureCard)
		a.vram.(*fakeVram).free[fixtureCard] = 20000
		a.flips[fixtureCard] = &flipTracker{anchorTS: clk.now(), holdSecs: 600}
		lines := traced(a)
		if err := a.store.insertClaim(fixtureCard, waitClaim{
			ClaimID: "c:resident:job-other", OwnerID: "resident", ClientID: "resident",
			JobID: "job-other", Unit: "model-coding", Priority: 1, CreatedAt: clk.now().Add(-1800 * time.Second), WaitStart: clk.now(),
		}); err != nil {
			t.Fatalf("seed resident claim: %v", err)
		}
		a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
		got := externalLines(lines)
		if len(got) != 1 || !strings.Contains(got[0], ` why="flip hold"`) {
			t.Fatalf("one external_claim line naming the flip hold, got:\n%s", strings.Join(got, "\n"))
		}
	})
}
