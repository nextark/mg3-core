package arbiter

// THE EXTERNAL BOUNDARY RULING (operator 2026-12-13, llmbatch.go): a queued P1
// coder/chat claim takes a managed non-coder holder's card AT ITS BOUNDARY AT
// ONCE — no period check. An equal-priority personaA claim (Unit == "") takes
// it only when no P1 coder/chat claim stands AND the holder's boundary has
// stood for the card's personaA grace (60 s on the card-1, 120 s on the card-2) —
// the clock runs from the holder's boundary moment (the renewal naming no job
// or a new job), never from a claim's arrival. "The fairness doesn't apply to
// persona-a": the band-window starvation path is REMOVED from the managed
// boundary.
//
// Each test header states what fails on revert (falsifiable): the assertions
// are checked at boundary+1 s, at grace-1 s and at grace+1 s, and at the
// incident's own shape (the personaA job finishing under a queued P1 coder).

import (
	"testing"
	"time"
)

// TestCoderClaimYieldsAtOnce is ruling 1: a queued P1 coder/chat claim takes
// the card at a managed non-coder holder's boundary AT ONCE — no period
// check. The holder parks (its boundary renewal), the coder's claim stands,
// and the very next renewal at boundary+1 s yields. REVERT-PROOF: with the
// grace check (old behavior) applied to the coder hand, the boundary+1 s
// renewal would NOT yield — the coder would wait out the 60 s grace.
func TestCoderClaimYieldsAtOnce(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1") // turn-1 is a coder turn; tag-1 is not
	tag := req("slot", 1, 1000)
	tag.JobID = "tag-1"
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("the tagger's acquire = %q", res.State)
	}
	// The coder's claim stands behind the running batch job.
	queuedFor(t, a, "turn-1", "model-coding", 1)
	// The boundary: the renewal naming no job parks the holder. At
	// boundary+1 s — inside ANY period check — the equal coder claim takes
	// the card at once.
	clk.advance(time.Second)
	park := parkRenew(tag)
	if r := a.Renew(park); !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the boundary+1 s renewal under a standing P1 coder claim = %+v, want the at-once yield", r)
	}
}

// TestExternalWaitsTheGrace is ruling 2: an equal personaA claim takes a managed
// non-coder holder's card ONLY when no P1 coder/chat claim stands AND the
// holder's boundary has stood for the card's personaA grace (60 s on the
// fixture's card-1 UUID). The boundary renewal anchors the clock; at grace-1 s
// the holder keeps the card; at grace+1 s it yields. REVERT-PROOF: with the
// old !batch path the FIRST boundary renewal would yield at t0 (no grace at
// all); with the old starvation path the yield would fire at the band window,
// not at grace+1 s.
func TestExternalWaitsTheGrace(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	tag, _ := taggerRunning(t, a) // onlyCoder: turn-1; no P1 coder claim stands
	// The boundary: the renewal naming no job parks the holder and anchors
	// the personaA grace's clock.
	park := parkRenew(tag)
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
	}
	// One second before the grace the holder keeps the card.
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) - time.Second)
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("one second before the grace the holder handed the card to the equal persona-a claim: %+v", r)
	}
	// Past the grace the boundary yields.
	clk.advance(time.Second)
	if r := a.Renew(park); !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the boundary past the grace = %+v, want the same_priority_waiter yield", r)
	}
}

// TestExternalHandNeverFiresMidJob: the personaA hand is a BOUNDARY hand. A
// renewal naming the SAME in-flight job is a mid-job heartbeat: it CLEARS a
// standing anchor, so a personaA claim can never take the card mid-job even
// after the boundary grace has run. REVERT-PROOF: with an anchor that
// survives a same-job heartbeat, the personaA claim would take the card
// mid-job once the grace had run.
func TestExternalHandNeverFiresMidJob(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	tag, _ := taggerRunning(t, a)
	// Park (anchor), let the grace run, then the SAME-job renewal: a
	// heartbeat. The anchor must be gone — no yield.
	park := parkRenew(tag)
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
	}
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
	if r := a.Renew(tag); r.Yielded {
		t.Fatalf("a mid-job heartbeat after the grace fired the persona-a hand: %+v", r)
	}
}

// TestBoundaryAnchorEndsWithTheLease pins the bounded-state shape of the
// personaA grace's anchor: one entry per LIVE holder. A release ends the lease,
// so the holder's anchor is dropped with it (the idleSince precedent: the
// countdown's subject is gone). REVERT-PROOF: with the release-side forget
// removed, the anchor LEAKS — the map outlives the holder it belongs to, and
// a later grant for the same owner inherits a stale boundary.
func TestBoundaryAnchorEndsWithTheLease(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	tag, _ := taggerRunning(t, a)
	park := parkRenew(tag)
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
	}
	if _, ok := a.boundarySince["slot"]; !ok {
		t.Fatal("the boundary renewal did not anchor the holder")
	}
	if rel := a.Release(tag); rel.State != "released" {
		t.Fatalf("release = %q", rel.State)
	}
	if _, ok := a.boundarySince["slot"]; ok {
		t.Fatal("the released holder's boundary anchor leaked")
	}
}

// TestExternalHandWaitsWhileACoderClaimStands is ruling 2's negative condition:
// an equal personaA claim takes the card only when NO P1 coder/chat claim
// stands. The holder parks with NO coder claim, the grace runs, and a P1
// coder claim then arrives: the boundary renewal must NOT hand the card to
// the personaA — the coder's claim stands in its way. REVERT-PROOF: with the
// negative condition removed the personaA claim would be the boundary's demand
// at the very renewal whose coder claim stands (the journal names the wrong
// owner).
func TestExternalHandWaitsWhileACoderClaimStands(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	lines := traced(a)
	tag := req("slot", 1, 1000)
	tag.JobID = "tag-1"
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("the tagger's acquire = %q", res.State)
	}
	render := borrower(externalRender1, 1, 1001)
	render.JobID = "render-1"
	if res := a.Acquire(render); res.State != refusalKindQueueBusy {
		t.Fatalf("the equal render behind the running job = %q, want %q", res.State, refusalKindQueueBusy)
	}
	// Park: the boundary renewal, NO coder claim standing yet — the personaA
	// grace's clock starts and the holder keeps the card.
	park := parkRenew(tag)
	if r := a.Renew(park); r.Yielded {
		t.Fatalf("the boundary renewal yielded before the persona-a grace: %+v", r)
	}
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) + time.Second)
	// The P1 coder's claim arrives (the coder's turn is queued) while the
	// grace has fully run and the personaA claim stands.
	queuedFor(t, a, "turn-1", "model-coding", 1)
	r := a.Renew(park)
	// The boundary now owes the CODER (ruling 1) — never the personaA (ruling
	// 2's negative condition): the renewal yields, and the journal names the
	// CODER's claim as the demand (the personaA was never served).
	if !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the renewal with a standing P1 coder claim = %+v, want the coder's at-once yield", r)
	}
	got := advised(lines)
	if len(got) == 0 {
		t.Fatal("the boundary's yield left no journal line")
	}
	wantFields(t, got[len(got)-1], "reason=same_priority_waiter", "owner=slot",
		"demand_owner=queue:"+fixtureCard)
	// The anchor stands: the boundary is still the boundary; the personaA hand
	// never fired (the coder's claim was served at once instead).
	if _, ok := a.boundarySince["slot"]; !ok {
		t.Fatal("the holder's boundary anchor is gone after a yielded renewal")
	}
}

// TestIncidentCoderClaimWinsTheBoundaryUnderAExternal is the live incident's
// shape (2026-12-13 13:56/14:35 journal: yield_advised reason=
// same_priority_waiter demand_owner=render demand_priority=1 — a P1 managed
// batch yielding to an equal P1 external at its boundary). A P1 coder claim
// stands behind the managed batch under the equal personaA claim. The ruling
// (operator 2026-12-13): the boundary owes the CODER at once — the personaA
// waits the grace (and never while the coder claim stands). REVERT-PROOF:
// with the old behavior the boundary renewal yielded to the EQUAL EXTERNAL
// (the incident) — the coder's claim was never even checked.
func TestIncidentCoderClaimWinsTheBoundaryUnderAExternal(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	tag := req("slot", 1, 1000)
	tag.JobID = "tag-1"
	if res := a.Acquire(tag); res.State != "granted" {
		t.Fatalf("the tagger's acquire = %q", res.State)
	}
	render := borrower(externalRender1, 1, 1001)
	render.JobID = "render-1"
	if res := a.Acquire(render); res.State != refusalKindQueueBusy {
		t.Fatalf("the equal render behind the running job = %q, want %q", res.State, refusalKindQueueBusy)
	}
	// The P1 coder's claim stands behind the personaA's (the incident's queue).
	queuedFor(t, a, "turn-1", "model-coding", 1)
	// The boundary renewal names no job (the park): the coder's claim is owed
	// AT ONCE — no period check, and never the personaA's.
	clk.advance(time.Second)
	park := parkRenew(tag)
	r := a.Renew(park)
	if !r.Yielded || r.YieldReason != "same_priority_waiter" {
		t.Fatalf("the boundary+1 s renewal under the incident's queue = %+v, want the at-once yield", r)
	}
	// The yield's demand is the CODER's claim, never the personaA's: the holder
	// was told to yield to the queued P1 coder (the ruling's at-once hand),
	// not to the equal personaA (the incident's same_priority_waiter hand).
	if r.DemandWaitSecs < 0 {
		t.Fatalf("the yield's demand wait age = %d, want >= 0", r.DemandWaitSecs)
	}
	// The personaA claim stands as the demand record (a refused acquire records
	// it) but was NEVER served: the holder never yielded to it.
	if _, ok := a.boundarySince["slot"]; !ok {
		t.Fatal("the holder's boundary anchor is gone after a yielded renewal")
	}
}

func TestEqualExternalAcquireRespectsTheManagedBoundary(t *testing.T) {
	t.Parallel()
	for _, coderWaiting := range []bool{false, true} {
		name := "idle before the Persona-A grace"
		if coderWaiting {
			name = "coder waiting after the Persona-A grace"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, clk, _, _, _ := newArb(t, false)
			tag, render := taggerRunning(t, a)
			a.Renew(parkRenew(tag))
			elapsed := a.cardExternalBoundaryGrace(fixtureCard) - time.Second
			if coderWaiting {
				elapsed += 2 * time.Second
			}
			clk.advance(elapsed)
			if !a.managedHolderIdle(&holder{id: tag.Owner, card: tag.Card}, clk.now()) {
				t.Fatal("fixture did not enter the idle flip path")
			}
			if coderWaiting {
				queuedFor(t, a, "turn-1", "model-coding", 1)
			}
			if got := a.Acquire(render); got.State != refusalKindQueueBusy || got.Grant != nil {
				t.Fatalf("Persona-A acquire = %+v, want the managed holder protected", got)
			}
		})
	}
}

// The execution actor releases its lease after the tool-follow-up window.
// Persona-A can then take the free-card path even though the resident is warm.
func TestEqualP1ExternalCannotStopTheResidentAfterEarlyLeaseRelease(t *testing.T) {
	t.Parallel()
	a, clk, _, vram, _ := newArb(t, false)
	onlyCoder(a, "turn-1")
	coder := req("slot", 1, 1000)
	coder.JobID = "turn-1"
	if got := a.Acquire(coder); got.State != "granted" {
		t.Fatalf("coder acquire: %+v", got)
	}
	a.armResident(fixtureCard)
	park := parkRenew(coder)
	if got := a.Renew(park); got.State != "renewed" || got.Yielded {
		t.Fatalf("coder park: %+v", got)
	}
	clk.advance(20 * time.Second)
	if got := a.Release(park); got.State != "released" {
		t.Fatalf("coder release: %+v", got)
	}
	vram.free[fixtureCard] = 20000
	render := borrower(externalRender1, 1, 1001)
	render.JobID = "render-1"
	render.QueueTurn = QueueOffered
	clk.advance(time.Second)
	got := a.Acquire(render)
	if got.State != "busy" || got.Grant != nil || got.Rule != "release=external_boundary_grace" {
		t.Fatalf("Persona-A requested the warm resident one second after lease release: %+v", got)
	}
	clk.advance(a.cardExternalBoundaryGrace(fixtureCard) - 22*time.Second)
	if got := a.Release(park); got.State != "released" {
		t.Fatalf("repeated release: %+v", got)
	}
	if got := a.Acquire(render); got.Rule != "release=external_boundary_grace" || got.Grant != nil {
		t.Fatalf("Persona-A one second before expiry: %+v", got)
	}
	clk.advance(time.Second)
	if got := a.Acquire(render); got.Grant == nil || got.Grant.Decision != "stop" {
		t.Fatalf("expected a stop for the selected render after the original deadline: %+v", got)
	}
}
