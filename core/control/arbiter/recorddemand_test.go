package arbiter

// Demand-only entry point (INV-arbiter-11/12, INV-execution-6): recording
// demand must NEVER grant. The free-card case is the one the Acquire path
// would have GRANTED (the card is empty and the VRAM probe proves the floor),
// so it is the exact case that pins "never a lease, never a grant" — POS+NEG:
// the durable claim is recorded, no lease row exists, no grant happened, and
// subsequent normal admission still works. Plus the live-owner proof gate
// (unknown or unproven demand is not authority) and the (client, job) keying.

import (
	"testing"
	"time"
)

// demandReq is one waiting job's typed demand row as a lease-API request
// (resident unit + job id + live owner proof: the owner's recorded PID is the
// proof's identity).
func demandReq(card, owner, unit, job string, pid int) Request {
	return Request{
		Card:       card,
		Owner:      owner,
		Unit:       unit,
		Priority:   2,
		TTLSeconds: 300,
		OwnerPID:   pid,
		JobID:      job,
		Reason:     "waiting demand (INV-arbiter-12)",
	}
}

// TestRecordDemandOnFreeCardNeverGrants is the deliverable's POS+NEG: a
// demand delivery on a FREE card records the claim and leaves the card free.
// POS: the outcome is DemandRecorded and the durable waiting claim is live
// (the store row and the claimable cooloff both see it). NEG: no lease row is
// created (store truth, not inference), the outcome is never "granted", and a
// subsequent normal admission on the same card is granted outright — the
// delivery took nothing.
func TestRecordDemandOnFreeCardNeverGrants(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // thirdCard's floor is 30000 (regdir/cards.json)

	// The demand holder's identity is real lease activity: its own lease on a
	// second card, live through the whole transition (the typed row's facts
	// are the ledger's own records, never seeded).
	if res := a.Acquire(reqOn(thirdCard, "owner-resident", 2, 1000)); res.State != "granted" {
		t.Fatalf("demand holder identity grant = %q, want granted", res.State)
	}

	// POS: the delivery lands the durable waiting claim on the FREE fixture
	// card with the live-owner proof.
	res := a.RecordDemand(demandReq(fixtureCard, "owner-resident", "model-coding", "job-waiting", 1000))
	if res.State != DemandRecorded {
		t.Fatalf("RecordDemand on a free card = %q, want %q (recording demand never grants)", res.State, DemandRecorded)
	}
	if res.State == "granted" {
		t.Fatal("recording demand must never answer granted")
	}

	// NEG (no lease row): the demand delivery created no lease — the store
	// holds nothing on the free card.
	rows, err := a.store.holdersOnCard(fixtureCard)
	if err != nil {
		t.Fatalf("holdersOnCard: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("recording demand must leave no lease row, got %d rows", len(rows))
	}

	// POS (claim recorded): the durable (client, job) claim is live and the
	// demand view counts it as the cooloff evidence.
	live, err := a.store.claimExists(fixtureCard, claimID("owner-resident", "job-waiting"))
	if err != nil {
		t.Fatalf("claimExists: %v", err)
	}
	if !live {
		t.Fatal("the demand delivery must land the durable waiting claim")
	}
	rep := a.Claimable(fixtureCard)
	if !rep.Reported || rep.Cooloff.State != StateActive {
		t.Fatalf("the recorded demand claim must be the cooloff evidence, got %+v", rep)
	}

	// POS+NEG (the card is free; subsequent normal admission still works): a
	// normal admission on the very card is granted outright. Under the
	// regression this pins (demand routed through the admission path) the
	// delivery would have taken the card and this grant would be refused.
	if res := a.Acquire(req("coder", 1, 1001)); res.State != "granted" {
		t.Fatalf("subsequent normal admission = %q, want granted (the demand delivery leaves the card free)", res.State)
	}
}

// TestRecordDemandRefusesUnprovenDemand is the live-owner-proof gate's POS+NEG
// ("unknown or unproven demand is not authority"): an owner with no lease row,
// a dead identity and a mismatched claimed PID record NOTHING (owner_unproven),
// the owner's own in-flight job is not waiting demand (not_ready), an unknown
// card fences (no_card), and a DIFFERENT job behind its own owner's lease is
// real demand (recorded).
func TestRecordDemandRefusesUnprovenDemand(t *testing.T) {
	a, _, liv, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // thirdCard's floor is 30000 (regdir/cards.json)

	// NEG (unknown demand): an owner with no lease activity at all.
	res := a.RecordDemand(demandReq(fixtureCard, "ghost", "model-coding", "job-ghost", 1001))
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("demand with no lease activity behind it = %q, want %q", res.State, refusalKindOwnerUnproven)
	}
	if live, _ := a.store.claimExists(fixtureCard, claimID("ghost", "job-ghost")); live {
		t.Fatal("unproven demand must record nothing")
	}

	if r := a.Acquire(reqOn(thirdCard, "owner-resident", 2, 1000)); r.State != "granted" {
		t.Fatalf("demand holder identity grant = %q, want granted", r.State)
	}

	// NEG (unproven identity): the recorded owner identity no longer matches
	// the live process — a heartbeat alone is never liveness (INV-arbiter-1).
	liv.markGone(1000)
	res = a.RecordDemand(demandReq(fixtureCard, "owner-resident", "model-coding", "job-waiting", 1000))
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("demand with a dead owner identity = %q, want %q", res.State, refusalKindOwnerUnproven)
	}
	if live, _ := a.store.claimExists(fixtureCard, claimID("owner-resident", "job-waiting")); live {
		t.Fatal("unproven demand must record nothing")
	}
	delete(liv.gone, 1000)

	// NEG (mismatched proof): the request's claimed owner PID is not the
	// lease row's recorded identity — the typed row's proof names a different
	// owner than the lease records.
	res = a.RecordDemand(demandReq(fixtureCard, "owner-resident", "model-coding", "job-waiting", 1001))
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("demand with a mismatched owner PID = %q, want %q", res.State, refusalKindOwnerUnproven)
	}
	if live, _ := a.store.claimExists(fixtureCard, claimID("owner-resident", "job-waiting")); live {
		t.Fatal("unproven demand must record nothing")
	}

	// NEG (own in-flight job): the owner's own in-flight job on its card is
	// the lease it already holds, not waiting demand (the (client, job) skip
	// the refusal path applies — INV-arbiter-11).
	res = a.RecordDemand(demandReq(thirdCard, "owner-resident", "model-coding", "job-owner-resident", 1000))
	if res.State != refusalKindNotReady {
		t.Fatalf("demand for the owner's own in-flight job = %q, want %q", res.State, refusalKindNotReady)
	}
	if live, _ := a.store.claimExists(thirdCard, claimID("owner-resident", "job-owner-resident")); live {
		t.Fatal("the owner's own in-flight job must record no demand claim")
	}

	// POS (real demand): a DIFFERENT job waiting behind its own owner's lease
	// is real demand and is recorded.
	res = a.RecordDemand(demandReq(thirdCard, "owner-resident", "model-coding", "job-other", 1000))
	if res.State != DemandRecorded {
		t.Fatalf("demand for a different job behind its owner's lease = %q, want %q", res.State, DemandRecorded)
	}
	if live, _ := a.store.claimExists(thirdCard, claimID("owner-resident", "job-other")); !live {
		t.Fatal("real waiting demand must land its durable claim")
	}

	// NEG (unknown card): the named fence every entry point carries.
	res = a.RecordDemand(demandReq("GPU-unknown", "owner-resident", "model-coding", "job-x", 1000))
	if res.State != refusalKindNoCard {
		t.Fatalf("RecordDemand on an unknown card = %q, want %q", res.State, refusalKindNoCard)
	}
	if res.RetryAfter != retryUnknownCardSecs*time.Second {
		t.Fatalf("unknown-card retry hint = %v, want %ds", res.RetryAfter, retryUnknownCardSecs)
	}
}

// TestRecordDemandRefreshesClaimWaitAnchor is the INV-arbiter-11 keyed-life
// pair for the demand entry point: a repeat delivery by the same (client, job)
// refreshes the claim's wait-start anchor while keeping its original arrival —
// the refresh extends the claim's life under the refusal-freshness window.
func TestRecordDemandRefreshesClaimWaitAnchor(t *testing.T) {
	a, clk, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // thirdCard's floor is 30000 (regdir/cards.json)
	if res := a.Acquire(reqOn(thirdCard, "owner-resident", 2, 1000)); res.State != "granted" {
		t.Fatalf("demand holder identity grant = %q, want granted", res.State)
	}
	if res := a.RecordDemand(demandReq(fixtureCard, "owner-resident", "model-coding", "job-waiting", 1000)); res.State != DemandRecorded {
		t.Fatalf("first delivery = %q, want %q", res.State, DemandRecorded)
	}
	first, err := a.store.claimExists(fixtureCard, claimID("owner-resident", "job-waiting"))
	if err != nil || !first {
		t.Fatalf("claim after first delivery: %v %v", first, err)
	}
	clk.advance(30 * time.Second)
	if res := a.RecordDemand(demandReq(fixtureCard, "owner-resident", "model-coding", "job-waiting", 1000)); res.State != DemandRecorded {
		t.Fatalf("repeat delivery = %q, want %q (the upsert refreshes, it never duplicates)", res.State, DemandRecorded)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("the repeat delivery must refresh the one keyed claim, got %d claims", len(claims))
	}
	if !claims[0].WaitStart.Equal(clk.now()) {
		t.Fatalf("the refresh must retarget the wait-start anchor to now, got %v want %v", claims[0].WaitStart, clk.now())
	}
}
