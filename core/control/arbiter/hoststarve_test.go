package arbiter

// The band wait window holds across the host-RAM exclusion (CO-66; the one
// starvation bound until 2026-11-25, docs/QUEUE_PLAN.md R2). The
// measured shape, 2026-11-12 04:01-04:42: one `excluded_runtime-persona-m` P2 job asked the
// card-2 307 times and was refused before loading every time, while personaA held
// the card-1 at P2 as one batch (its next job granted with no gap); Persona-m
// cancelled the job starved. an excluded runtime is refused while an external lease lives on
// any card, and personaA's boundary weighed only its own card's claims.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// hostBandWaits is the live queue.band_wait_secs table.
var hostBandWaits = r2BandWaits

const (
	externalLease     = "gpu-persona-a-000000000001"
	externalNextLease = "gpu-persona-a-000000000002"
	hostStarveBound = 900 // W(2): the window of the measured P2 claims
)

// starvingHost sets the measured shape up: personaA (external, P2) renders on the
// third card, its GPU work observable while rendering is true; the an excluded runtime
// slot's P2 job is refused on the fixture card. The slot asks again every
// minute, inside its claim's life.
func starvingHost(t *testing.T) (a *Arbiter, clk *fakeClock, lines *[]string, rendering *bool, excluded_runtime, personaA Request) {
	t.Helper()
	a, clk, vr := newExcludedPeerArbBandWaits(t, hostBandWaits)
	vr.free[fixtureCard], vr.free[thirdCard] = 30000, 40000
	rendering = new(bool)
	a.SetBlockingProcsProbe(func(card string) (int, error) {
		if card == thirdCard && *rendering {
			return 1, nil
		}
		return 0, nil
	})
	personaA = borrowerOn(thirdCard, externalLease, 2, 1001)
	personaA.JobID = "render-0"
	if res := a.Acquire(personaA); res.State != "granted" {
		t.Fatalf("persona-a's first render = %q, want granted", res.State)
	}
	*rendering = true
	lines = traced(a)
	excluded_runtime = reqUnit(fixtureCard, "slot-card-2", excludedPeerKey, 2, 1000)
	excluded_runtime.JobID = "excluded_runtime-persona-m-1"
	return a, clk, lines, rendering, excluded_runtime, personaA
}

// profileSAsks moves the clock one minute and the an excluded runtime slot asks again, inside
// its claim's life (refusal_fresh_secs 120 in the fixture); it is refused.
func profileSAsks(t *testing.T, a *Arbiter, clk *fakeClock, excluded_runtime Request) {
	t.Helper()
	clk.advance(time.Minute)
	if res := a.Acquire(excluded_runtime); res.State != refusalKindHostLock {
		t.Fatalf("an excluded runtime beside persona-a's live lease = %q, want %q", res.State, refusalKindHostLock)
	}
}

// The claim's first ask is minute 1, so it is past the bound from minute
// 1 + bound/60 on.
const starvedMinute = 1 + hostStarveBound/60

func TestStarvedProfileSTakesTheHostAtExternalsBoundary(t *testing.T) {
	t.Parallel()
	a, clk, lines, rendering, excluded_runtime, personaA := starvingHost(t)

	// Persona-A's batch renews naming a new job every minute (each its job
	// boundary). Inside the bound the batch keeps the host; at the first
	// boundary past it the host is owed to the an excluded runtime claim.
	yieldedAt := 0
	for minute := 1; minute <= starvedMinute+5 && yieldedAt == 0; minute++ {
		profileSAsks(t, a, clk, excluded_runtime)
		personaA.JobID = fmt.Sprintf("render-%d", minute)
		r := a.Renew(personaA)
		if !r.Yielded {
			continue
		}
		if r.YieldReason != "host_ram_priority" || r.YieldPriority != 2 {
			t.Fatalf("persona-a's yield = %+v, want host_ram_priority for the P2 claim", r)
		}
		yieldedAt = minute
	}
	if yieldedAt != starvedMinute {
		t.Fatalf("persona-a's batch yielded at minute %d, want %d (the first boundary past the bound)", yieldedAt, starvedMinute)
	}

	// Persona-A finishes the job, releases naming its next one, and asks for it at
	// once: that next job does not take the host back.
	*rendering = false
	if res, why := a.ReleaseWithNext(Request{Owner: externalLease}, NextClaim{Owner: externalNextLease, Priority: 2, JobID: "render-next"}); res.State != "released" || why != "" {
		t.Fatalf("persona-a's release = %q (%s)", res.State, why)
	}
	next := borrowerOn(thirdCard, externalNextLease, 2, 1001)
	next.JobID = "render-next"
	if res := a.Acquire(next); res.State != refusalKindHostLock {
		t.Fatalf("persona-a's next job past the starved an excluded runtime claim = %q, want %q", res.State, refusalKindHostLock)
	}
	if res := a.Acquire(excluded_runtime); res.State != "granted" {
		t.Fatalf("the starved an excluded runtime job after persona-a's boundary = %q, want granted", res.State)
	}

	// The journal: the refusals of one wait are one line naming the external
	// lease, and the wait's end is one line.
	var refused, granted []string
	for _, l := range *lines {
		if !strings.HasPrefix(l, "managed_claim ") {
			continue
		}
		if strings.Contains(l, " outcome=granted ") {
			granted = append(granted, l)
		} else {
			refused = append(refused, l)
		}
	}
	if len(refused) != 1 || len(granted) != 1 {
		t.Fatalf("one wait of %d refusals must be one refusal line and one grant line, got:\n%s",
			starvedMinute, strings.Join(append(refused, granted...), "\n"))
	}
	wantFields(t, refused[0], "card="+fixtureCard, "owner=slot-card-2", "job=excluded_runtime-persona-m-1",
		"unit="+excludedPeerKey, "priority=2", "outcome="+refusalKindHostLock, "why=external_lease_live")
	wantFields(t, granted[0], "job=excluded_runtime-persona-m-1", "outcome=granted")
}

// A batch that rides one job id yields once that job is past the turn bound,
// never before; a resume of its own job is the idempotent re-acquire, never
// barred; a new job is.
func TestStarvedProfileSTakesTheHostAtTheTurnBound(t *testing.T) {
	t.Parallel()
	a, clk, _, _, excluded_runtime, _ := starvingHost(t)
	const takenAt = starvedMinute - 4
	for minute := 1; minute <= takenAt; minute++ {
		profileSAsks(t, a, clk, excluded_runtime)
	}
	// Persona-A's next job, taken on a new lease while the claim is not yet
	// starved, rides one job id from here on.
	if res := a.Release(Request{Owner: externalLease}); res.State != "released" {
		t.Fatalf("release = %q", res.State)
	}
	// The release-side restore armed the resident; a unit-less acquire over
	// an armed resident is the flip family's stop-first path (turnbound_test.go).
	a.disarmResident(thirdCard)
	long := borrowerOn(thirdCard, externalNextLease, 2, 1001)
	long.JobID = "long-render"
	if res := a.Acquire(long); res.State != "granted" {
		t.Fatalf("persona-a's next job inside the bound = %q, want granted", res.State)
	}
	yieldedAt := 0
	for minute := takenAt + 1; minute <= takenAt+10 && yieldedAt == 0; minute++ {
		profileSAsks(t, a, clk, excluded_runtime)
		if minute == starvedMinute {
			a.disarmResident(thirdCard)
			if res := a.Acquire(long); res.State != "granted" {
				t.Fatalf("persona-a's resume of its own job = %q, want granted", res.State)
			}
			other := borrowerOn(thirdCard, "gpu-persona-a-000000000003", 2, 1001)
			if res := a.Acquire(other); res.State != refusalKindHostLock {
				t.Fatalf("a new job past the starved claim = %q, want %q", res.State, refusalKindHostLock)
			}
		}
		if r := a.Renew(long); r.Yielded {
			if r.YieldReason != "host_ram_priority" {
				t.Fatalf("the turn-bound yield = %+v, want host_ram_priority", r)
			}
			yieldedAt = minute
		}
	}
	// Taken at minute takenAt, its turn (300 s) is over from takenAt+6 on.
	if want := takenAt + extTurnBoundSecs/60 + 1; yieldedAt != want {
		t.Fatalf("the one-job batch yielded at minute %d, want %d (its turn bound, past the starvation bound)", yieldedAt, want)
	}
}

// Only what the window lifts: a weaker excluded claim past its own window is
// not promoted over a stronger external batch, and an equal claim inside its
// window (the longest one, a day) promotes nothing.
func TestTheHostTurnIsOwedOnlyToEqualStarvedOrStrongerClaims(t *testing.T) {
	t.Parallel()
	maxWaits := [5]int{86400, 86400, 86400, 86400, 86400}
	for name, tc := range map[string]struct {
		profileSPrio int
		waits      [5]int
		minutes    int // the claim's wait, one ask a minute
		yields     bool
	}{
		"equal, starved":            {2, hostBandWaits, hostBandWaits[1]/60 + 1, true},
		"stronger, not yet starved": {1, maxWaits, hostBandWaits[1]/60 + 1, true},
		"weaker, starved":           {3, hostBandWaits, hostBandWaits[2]/60 + 1, false},
		"equal, inside its window":  {2, maxWaits, hostBandWaits[1]/60 + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, clk, vr := newExcludedPeerArbBandWaits(t, tc.waits)
			vr.free[fixtureCard], vr.free[thirdCard] = 30000, 40000
			personaA := borrowerOn(thirdCard, externalLease, 2, 1001)
			personaA.TTLSeconds = 7200 // one lease through the whole wait
			if res := a.Acquire(personaA); res.State != "granted" {
				t.Fatalf("persona-a = %q", res.State)
			}
			excluded_runtime := reqUnit(fixtureCard, "slot-card-2", excludedPeerKey, tc.profileSPrio, 1000)
			for i := 0; i < tc.minutes; i++ {
				clk.advance(time.Minute)
				a.Acquire(excluded_runtime)
			}
			personaA.JobID = "render-next"
			if r := a.Renew(personaA); r.Yielded != tc.yields {
				t.Fatalf("persona-a's boundary yielded=%v (%+v), want %v", r.Yielded, r, tc.yields)
			}
			next := borrowerOn(thirdCard, externalNextLease, 2, 1001)
			next.JobID = "render-after"
			barred := a.Acquire(next).State == refusalKindHostLock
			if barred != tc.yields {
				t.Fatalf("persona-a's next lease barred=%v, want %v", barred, tc.yields)
			}
		})
	}
}
