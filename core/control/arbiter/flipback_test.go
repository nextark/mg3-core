package arbiter

// The flip hold guards the card's resident against a borrower's flip; the flip
// BACK to the resident is the resident demand itself (the original
// arbiter.py:997-1012 defers only a borrower while another client's resident
// demand waits). 2026-11-17 13:43:56-13:51:33: the card-1 had swapped to
// card-a-q6 for a P4 job, the job ended, and the operator's P1 job for the
// resident card-a-q5 was answered `busy` "flip hold" every 30 s for 7.5 minutes
// on an idle card — barred by the queue's own waiting claim for that same job
// (owner queue:<card>), read as "other resident work".

import (
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// flipBackCard is the fixture card after a swap away from its resident: a peer
// runtime loaded (its VRAM below the floor), no lease row, the flip hold armed.
func flipBackCard(t *testing.T) (*Arbiter, *fakeClock, *fakeVram, *string) {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	loaded := "peer-x"
	a.SetResidencyReporter(func(string) bool { return loaded != "" })
	a.SetLoadedRuntimeReporter(func(string) string { return loaded })
	vr.free[fixtureCard] = 20000 // below the 30000 floor: the peer holds it
	a.flips[fixtureCard] = &flipTracker{anchorID: "slot", anchorTS: clk.now(), holdSecs: 600}
	return a, clk, vr, &loaded
}

// queueWaits lands the queue's own waiting claim for one job (queuedemand.go).
func queueWaits(t *testing.T, a *Arbiter, job, unit string, prio int) {
	t.Helper()
	if err := a.SignalQueueDemand(QueueDemand{Card: fixtureCard, Owner: "queue:" + fixtureCard,
		JobID: job, Unit: unit, Priority: prio}); err != nil {
		t.Fatalf("queue demand: %v", err)
	}
}

func TestTheFlipBackToTheResidentIsNotHeld(t *testing.T) {
	t.Parallel()
	a, _, vr, loaded := flipBackCard(t)
	queueWaits(t, a, "job-J", "model-coding", 1)

	slot := req("slot", 1, 1000) // Unit = the fixture's configured resident
	slot.JobID = "job-J"
	res := a.Acquire(slot)
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("the P1 flip back to the resident inside the hold = %q refusal=%+v grant=%+v, want the peer's stop",
			res.State, res.Refusal, res.Grant)
	}
	// The peer is gone: the retry is the flip's grant.
	*loaded, vr.free[fixtureCard] = "", 50000
	if res := a.Acquire(slot); res.State != "granted" {
		t.Fatalf("the flip back's retry = %q refusal=%+v, want granted", res.State, res.Refusal)
	}
}

// A borrower still does not flip the card past ANOTHER job's resident work
// that wins the tie (operator 2026-10-31: "Coder P1 vs Persona-A P1 — coder
// always wins"): no stop ships and nothing is granted.
func TestABorrowerDoesNotFlipPastAnotherJobsCoderTurn(t *testing.T) {
	t.Parallel()
	a, _, _, _ := flipBackCard(t)
	a.SetCoderTurnReporter(func(job string) bool { return job == "job-other" })
	queueWaits(t, a, "job-other", "model-coding", 1)
	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 1, 1001))
	if res.State == "granted" || res.Grant != nil || res.Refusal == nil {
		t.Fatalf("a P1 borrower behind another job's P1 coder turn = %q refusal=%+v grant=%+v, want a refusal with no stop",
			res.State, res.Refusal, res.Grant)
	}
}

// The flip back is not a licence for weak work to flip a hot card: the
// cool-off still refuses a P5 for the resident while the loaded peer served
// stronger demand inside the window, and its refusal names itself on the
// managed_claim line.
func TestAP5FlipBackStillWaitsOutTheCoolOffAndSaysSo(t *testing.T) {
	t.Parallel()
	a, clk, _, _ := flipBackCard(t)
	lines := traced(a)
	a.noteResidentActivity(fixtureCard, "peer-x", "", 4, clk.now().Add(-time.Second))
	weak := req("slot", 5, 1000)
	res := a.Acquire(weak)
	if res.State != "busy" || res.Grant != nil || res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "flip cool-off") {
		t.Fatalf("a P5 flip back over a hot peer = %q refusal=%+v grant=%+v, want the flip cool-off", res.State, res.Refusal, res.Grant)
	}
	got := managedLines(lines)
	if len(got) != 1 {
		t.Fatalf("one refusal must be one managed_claim line, got:\n%s", strings.Join(got, "\n"))
	}
	if !strings.Contains(got[0], ` why="flip cool-off`) {
		t.Fatalf("the managed_claim line must name the refusal:\n%s", got[0])
	}
}

// The 2026-11-18 01:07-01:15 deadlock on the card-2: inside the flip hold
// Persona-A's P2 claim was answered "flip hold" for equal-priority resident jobs
// with no session (persona-i-vision P2), and those jobs were answered
// higher_priority_waiter for Persona-A's claim (a job with no session yields to
// an equal external waiter). The card stood empty for 8.5 minutes. An equal
// resident claim that loses the tie does not bar the external flip; a
// stronger one, and an equal coder turn, still do.
func TestAnEqualResidentJobWithNoSessionDoesNotBarAnExternalFlipInsideTheHold(t *testing.T) {
	t.Parallel()
	a, _, _, _ := flipBackCard(t)
	queueWaits(t, a, "job-vision", "model-coding", 2)
	ext := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	res := a.Acquire(ext)
	if res.Refusal != nil && res.Refusal.Message == "flip hold" {
		t.Fatalf("a P2 external flip behind a P2 resident job with no session = %q %q, want the flip (that job cannot take the card past the claim)", res.State, res.Refusal.Message)
	}
	if res.Grant == nil || res.Grant.Decision != wire.RuntimeDecisionStop {
		t.Fatalf("a P2 external flip behind a P2 resident job with no session = %q refusal=%+v grant=%+v, want the stop", res.State, res.Refusal, res.Grant)
	}
	// The resident job behind it is refused, as the tie rule says: one of the
	// two always moves.
	job := req("slot", 2, 1000)
	job.JobID = "job-vision"
	if got := a.Acquire(job); got.State == "granted" {
		t.Fatalf("the P2 resident job past the external claim = granted, want it to wait for the batch")
	}
}

func TestAStrongerResidentJobStillBarsAnExternalFlipInsideTheHold(t *testing.T) {
	t.Parallel()
	a, _, _, _ := flipBackCard(t)
	queueWaits(t, a, "job-strong", "model-coding", 1)
	res := a.Acquire(borrower("gpu-persona-a-0123456789ab", 2, 1001))
	if res.State == "granted" || res.Grant != nil || res.Refusal == nil {
		t.Fatalf("a P2 external flip behind P1 resident work = %q refusal=%+v grant=%+v, want a refusal with no stop", res.State, res.Refusal, res.Grant)
	}
}
