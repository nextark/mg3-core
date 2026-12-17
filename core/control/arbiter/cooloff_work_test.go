package arbiter

// The flip cool-off protects the hot model against a flip; it does not stop
// that model from working. 2026-11-14 20:53-20:55 (arbiter TODO): after a P1
// turn on the card-1, Persona-A's P2 claim waited out the 120 s cool-off and the
// same waiting claim barred the resident's queued P5 work
// (higher_priority_waiter), so the card sat idle with work queued on both
// sides (operator: "I never want to have either card idle if there's work
// queued for both of them").

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// cooloffCard is the fixture card with its resident loaded and hot: a P1
// coder turn on it was granted and released just now. Only that job carries a
// conversation session.
func cooloffCard(t *testing.T) (*Arbiter, *fakeClock) {
	t.Helper()
	return hotCard(t, func(job string) bool { return job == "job-slot-p1" })
}

// hotCard is the fixture card after a P1 job on its resident; coder says
// which jobs are coder turns.
func hotCard(t *testing.T, coder func(job string) bool) (*Arbiter, *fakeClock) {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(coder)
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000 // the resident holds the VRAM
	p1 := req("slot-p1", 1, 1000)
	if res := a.Acquire(p1); res.State != "granted" {
		t.Fatalf("the P1 turn = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	if res := a.Release(p1); res.State != "released" {
		t.Fatalf("release the P1 turn = %+v", res)
	}
	return a, clk
}

// externalWaits is Persona-A's P2 ask inside the cool-off: busy, no stop, its
// claim stands.
func externalWaits(t *testing.T, a *Arbiter) Request {
	t.Helper()
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	res := a.Acquire(ext)
	if res.State != "busy" || res.Grant != nil || res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the P2 flip inside the cool-off = %q refusal=%+v grant=%+v, want the cool-off busy", res.State, res.Refusal, res.Grant)
	}
	return ext
}

func TestTheResidentWorksThroughTheFlipCooloff(t *testing.T) {
	t.Parallel()
	a, clk := cooloffCard(t)
	clk.advance(5 * time.Second)
	ext := externalWaits(t, a)

	// Operator ruling 2026-12-06 ("a p5 has to give much more time cooloff
	// (and used to) to a p1 before a p5 takes it after a p1 last turn ended"):
	// a strictly weaker warm-adopt waits out the coder's cool-off too — the
	// cool-off is the hot model's window against strictly weaker work whether
	// it would flip the resident or adopt it (2026-12-06 17:19:46: a P5 took
	// the card-2's resident the second a coder turn ended, ran 24 s, and the
	// coder's follow-up waited and paid a 105 s cold prefill). The refusal
	// leaves the P5's claim standing (INV-arbiter-11); the P1's own return is
	// never held (equal-or-stronger work is never refused by the cool-off).
	p5 := req("slot-p5", 5, 1002)
	res := a.Acquire(p5)
	if res.State != "busy" || res.Grant != nil || res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the resident's P5 adopt inside the coder's cool-off = %q refusal=%+v grant=%+v, want the cool-off busy",
			res.State, res.Refusal, res.Grant)
	}

	// The P5's activity does not end the P1's cool-off: Persona-A still waits
	// it out (no flip the cool-off exists to prevent).
	clk.advance(5 * time.Second)
	if res := a.Acquire(ext); res.State != "busy" || res.Grant != nil {
		t.Fatalf("the P2 flip after the P5's refused ask, inside the P1's cool-off = %q grant=%+v, want busy with no stop", res.State, res.Grant)
	}

	// Past the P1's cool-off the refused P5's standing claim takes the card:
	// the adopt runs, nothing loads, nothing stops.
	clk.advance(a.cardFlipCooloff(fixtureCard))
	if res := a.Acquire(p5); res.State != "granted" || len(res.StoppedUnits) != 0 {
		t.Fatalf("the P5 past the cool-off = %q refusal=%+v stopped=%v, want granted with no stop",
			res.State, res.Refusal, res.StoppedUnits)
	}
	if res := a.Release(p5); res.State != "released" {
		t.Fatalf("release the P5 = %+v", res)
	}

	// A new Persona-A claim past the cool-off takes the card: the flip ships.
	if res := a.Acquire(ext); res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P2 past the cool-off = %q refusal=%+v grant=%+v, want the resident's stop", res.State, res.Refusal, res.Grant)
	}
}

// Past the cool-off the claim bars weaker work again: the card is the
// claim's at the boundary (the handoff rule).
func TestPastTheCooloffTheClaimBarsWeakerResidentWork(t *testing.T) {
	t.Parallel()
	a, clk := cooloffCard(t)
	clk.advance(5 * time.Second)
	externalWaits(t, a)
	clk.advance(a.cardFlipCooloff(fixtureCard) - 6*time.Second) // the claim asks again on its hint
	externalWaits(t, a)
	clk.advance(2 * time.Second) // the P1's cool-off is over; the claim stands
	res := a.Acquire(req("slot-p5", 5, 1002))
	if res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the resident's P5 past the cool-off = %q refusal=%+v, want %s", res.State, res.Refusal, refusalKindHigherPriorityWaiter)
	}
}

// The cool-off is the coder's (operator 2026-10-29: "a P1 coding job should
// not yield to a P2 persona-a"). A P1 job with no session keeps no model hot
// against an external claim: 2026-11-18 00:04-00:10, after two P1 market
// reads (`persona-m-mind`, no session) the cool-off held Persona-A's P2 claim, the
// resident's P5 work ran past it, and 48 stills waited 3.6 minutes behind a
// P5 job. The claim takes the card at the boundary and nothing weaker starts
// past it.
func TestAJobWithNoSessionArmsNoCooloffAgainstAnExternalClaim(t *testing.T) {
	t.Parallel()
	a, clk := hotCard(t, func(string) bool { return false })
	clk.advance(5 * time.Second)

	// Persona-A's P2 ask right after the P1 read: the flip ships, no cool-off.
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	res := a.Acquire(ext)
	if res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("the P2 claim after a P1 job with no session = %q %q, want no cool-off", res.State, res.Refusal.Message)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P2 claim after a P1 job with no session = %q refusal=%+v grant=%+v, want the resident's stop", res.State, res.Refusal, res.Grant)
	}
}

// The other half of the same night: the claim stands (the card is still the
// holder's, mid-job), the P1 job ends, and the holder's next, weaker job is
// refused past the claim instead of riding a cool-off.
func TestAWeakerJobDoesNotStartPastAnExternalClaimAfterAJobWithNoSession(t *testing.T) {
	t.Parallel()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	a.armResident(fixtureCard)
	vr.free[fixtureCard] = 20000
	p1 := req("slot", 1, 1000)
	p1.JobID = "job-read"
	if res := a.Acquire(p1); res.State != "granted" {
		t.Fatalf("the P1 read = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
	clk.advance(10 * time.Second)
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	if res := a.Acquire(ext); res.Grant != nil {
		t.Fatalf("the P2 claim against the running P1 read = %q grant=%+v, want it to wait", res.State, res.Grant)
	}
	clk.advance(20 * time.Second)
	// The read is done; the slot asks for its next job, a P5, on its own row.
	p5 := req("slot", 5, 1000)
	p5.JobID = "job-mind"
	res := a.Acquire(p5)
	if res.State != refusalKindHigherPriorityWaiter {
		t.Fatalf("the slot's P5 job past the standing P2 claim = %q refusal=%+v, want %s", res.State, res.Refusal, refusalKindHigherPriorityWaiter)
	}
}
