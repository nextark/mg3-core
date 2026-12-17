package arbiter

import (
	"testing"
	"time"
)

// A managed claim the host lock refuses is listed with its unit, priority, the
// kind of the refusing fact and its arrival, so a polite background consumer of
// host RAM can see it and yield (2026-11-17: the status read showed it nowhere
// and the claim waited out its client deadline). The external requester's own
// lease is no such claim, and a wait that ended is not listed.
func TestHostRefusedClaimsNameTheManagedWait(t *testing.T) {
	t.Parallel()
	a, clk, _, _, excluded_runtime, _ := starvingHost(t)

	if got, err := a.HostRefusedClaims(); err != nil || len(got) != 0 {
		t.Fatalf("before any refusal = %+v, %v; want empty", got, err)
	}
	profileSAsks(t, a, clk, excluded_runtime)
	arrived := clk.now()
	profileSAsks(t, a, clk, excluded_runtime) // a refresh keeps the arrival

	got, err := a.HostRefusedClaims()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("claims = %+v, want the one an excluded runtime wait", got)
	}
	c := got[0]
	if c.Card != fixtureCard || c.Unit != excludedPeerKey || c.Priority != 2 || c.Why == "" || c.Why == "-" || !c.Since.Equal(arrived) {
		t.Errorf("claim = %+v, want card %s unit %s P2 with a named why since %v", c, fixtureCard, excludedPeerKey, arrived)
	}

	// The slot stops asking: the claim lapses and the wait is over.
	clk.advance(3 * time.Minute)
	if got, err := a.HostRefusedClaims(); err != nil || len(got) != 0 {
		t.Fatalf("after the claim lapsed = %+v, %v; want empty", got, err)
	}
}
