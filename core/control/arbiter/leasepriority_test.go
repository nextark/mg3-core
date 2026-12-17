package arbiter

// INV-queue-4 at the lease boundary: the card lease carries the job's ADMITTED
// priority UNCHANGED. This suite asserts the RECORDS (the executed lease row
// and the durable waiting claim) at row level: what the lease executes with is
// what the admission admitted — never a default, never a re-floor, never a
// renew-time re-rank — and an out-of-range value is rejected rather than
// repaired (the boundary validates, it never re-decides).

import (
	"testing"
)

// recordedHolder returns the persisted lease row for owner on card.
func recordedHolder(t *testing.T, a *Arbiter, card, owner string) (leaseRow, bool) {
	t.Helper()
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		t.Fatalf("holdersOnCard(%s): %v", card, err)
	}
	for _, r := range rows {
		if r.ownerID == owner {
			return r, true
		}
	}
	return leaseRow{}, false
}

// recordedClaim returns the durable waiting claim for (client, job) on card.
func recordedClaim(t *testing.T, a *Arbiter, card, client, job string) (waitClaim, bool) {
	t.Helper()
	claims, err := a.store.waitClaims(card, a.now(), 0)
	if err != nil {
		t.Fatalf("waitClaims(%s): %v", card, err)
	}
	for _, c := range claims {
		if c.ClaimID == claimID(client, job) {
			return c, true
		}
	}
	return waitClaim{}, false
}

// TestAcquireRecordsTheAdmittedPriorityUnchanged pins the positive record:
// a lease acquired for a P1 job records P1 and a P4 job leases as 4 — the
// exact admitted value, on the executed lease row (INV-queue-4).
func TestAcquireRecordsTheAdmittedPriorityUnchanged(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // thirdCard's floor is 30000 (regdir/cards.json)

	if res := a.Acquire(req("p1job", 1, 1000)); res.State != "granted" {
		t.Fatalf("P1 acquire = %q, want granted", res.State)
	}
	row, ok := recordedHolder(t, a, fixtureCard, "p1job")
	if !ok {
		t.Fatal("P1 lease row was not recorded")
	}
	if row.priority != 1 {
		t.Errorf("P1 job's lease recorded priority %d, want 1 (unchanged, never a default)", row.priority)
	}

	if res := a.Acquire(reqOn(thirdCard, "p4job", 4, 1001)); res.State != "granted" {
		t.Fatalf("P4 acquire = %q, want granted", res.State)
	}
	row, ok = recordedHolder(t, a, thirdCard, "p4job")
	if !ok {
		t.Fatal("P4 lease row was not recorded")
	}
	if row.priority != 4 {
		t.Errorf("P4 job's lease recorded priority %d, want 4 (unchanged, never re-floored)", row.priority)
	}
}

// TestAcquireRejectsAnOutOfRangeAdmittedPriority pins the negative rule: the
// lease boundary VALIDATES the admitted priority (0-5, INV-queue-3 as amended
// 2026-12-14 — 0 is the operator's P0 root lane) and never re-decides it — an
// out-of-range value is refused, not clamped, defaulted or re-ranked, and it
// records no lease row.
func TestAcquireRejectsAnOutOfRangeAdmittedPriority(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	for _, bad := range []int{-1, 6, 99} {
		res := a.Acquire(req("bad", bad, 1000))
		if res.State != refusalKindOther {
			t.Errorf("Acquire(priority=%d) = %q, want %q (rejected, never re-decided)", bad, res.State, refusalKindOther)
		}
		if res.Refusal == nil {
			t.Errorf("Acquire(priority=%d) refused with no explanation", bad)
		}
	}
	if _, ok := recordedHolder(t, a, fixtureCard, "bad"); ok {
		t.Error("an out-of-range priority recorded a lease row: the boundary must reject, never repair")
	}
	// The P0 root lane (priority 0) is admitted: it is the strongest band, not
	// out of range (INV-queue-3 as amended 2026-12-14).
	if res := a.Acquire(req("root", 0, 1000)); res.State != "granted" {
		t.Errorf("Acquire(priority=0) = %q, want granted (the P0 root lane is admitted)", res.State)
	}
	// The rejection corrupts nothing: an admitted priority still grants.
	if res := a.Acquire(req("good", 2, 1000)); res.State == "granted" {
		t.Fatal("P2 waiter stole the card from the live P0 root-lane holder")
	}
}

// TestRefusedAcquireRecordsTheClaimPriorityFromTheRequest pins the claim
// side of the record: the durable waiting claim carries the request's admitted
// priority — from the request, never a default.
func TestRefusedAcquireRecordsTheClaimPriorityFromTheRequest(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 3, 1000)); res.State != "granted" {
		t.Fatalf("holder acquire = %q, want granted", res.State)
	}
	for _, prio := range []int{1, 4, 5} {
		owner := "w" + string(rune('0'+prio))
		if res := a.Acquire(req(owner, prio, 1001)); res.State == "granted" {
			t.Fatalf("waiter at P%d stole the card from a live holder", prio)
		}
		c, ok := recordedClaim(t, a, fixtureCard, owner, "job-"+owner)
		if !ok {
			t.Fatalf("refused P%d waiter recorded no durable claim", prio)
		}
		if c.Priority != prio {
			t.Errorf("P%d waiter's claim recorded priority %d (INV-queue-4: unchanged)", prio, c.Priority)
		}
	}
}

// TestRenewRanksDemandAgainstTheRecordedLeasePriority pins "never re-ranked at
// the lease": the renew-side yield comparison uses the lease's RECORDED
// admitted priority, so a renew-time claim can neither promote a P4 lease out
// of a yield nor demote a P1 lease into one.
func TestRenewRanksDemandAgainstTheRecordedLeasePriority(t *testing.T) {
	// A P4 lease must yield to a P2 claim even if the renewal CLAIMS P1.
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 4, 1000)); res.State != "granted" {
		t.Fatalf("P4 holder = %q, want granted", res.State)
	}
	if res := a.Acquire(req("w", 2, 1001)); res.State == "granted" {
		t.Fatal("P2 waiter stole the card from a live holder")
	}
	lie := req("h", 1, 1000) // the renewal claims P1 — a re-rank if honored
	res := a.Renew(lie)
	if !res.Yielded || res.YieldPriority != 2 {
		t.Fatalf("renew of a P4 lease = yielded %v yprio %d, want true/2 (the comparison reads the recorded 4, not the claimed 1)", res.Yielded, res.YieldPriority)
	}

	// A P1 lease must NOT yield to a P2 claim even if the renewal CLAIMS P5.
	b, _, _, _, _ := newArb(t, false)
	if res := b.Acquire(req("h2", 1, 1000)); res.State != "granted" {
		t.Fatalf("P1 holder = %q, want granted", res.State)
	}
	if res := b.Acquire(req("w2", 2, 1001)); res.State == "granted" {
		t.Fatal("P2 waiter stole the card from a live P1 holder")
	}
	lie2 := req("h2", 5, 1000) // the renewal claims P5 — a re-rank if honored
	if res := b.Renew(lie2); res.Yielded {
		t.Fatalf("renew of a P1 lease reported yield %+v: the comparison reads the recorded 1, not the claimed 5", res)
	}
}

// TestRecordDemandRecordsTheAdmittedPriorityOnTheClaim pins the demand
// adapter's half of INV-queue-4: the typed demand row's durable claim carries
// the admitted priority unchanged (the adapter never promotes or demotes it),
// and an out-of-range value is rejected.
func TestRecordDemandRecordsTheAdmittedPriorityOnTheClaim(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // thirdCard's floor is 30000 (regdir/cards.json)
	// The demand holder's real lease activity (its identity row).
	if res := a.Acquire(reqOn(thirdCard, "demander", 2, 1001)); res.State != "granted" {
		t.Fatalf("demand holder identity grant = %q, want granted", res.State)
	}
	res := a.RecordDemand(Request{
		Card: fixtureCard, Owner: "demander",
		JobID: "job-wait", Priority: 1, TTLSeconds: 300, OwnerPID: 1001,
		Reason: "waiting demand (INV-arbiter-12)",
	})
	if res.State != DemandRecorded {
		t.Fatalf("RecordDemand = %q, want %q", res.State, DemandRecorded)
	}
	c, ok := recordedClaim(t, a, fixtureCard, "demander", "job-wait")
	if !ok {
		t.Fatal("demand recorded no durable claim")
	}
	if c.Priority != 1 {
		t.Errorf("demand claim recorded priority %d, want 1 (the admitted priority, unchanged)", c.Priority)
	}

	// NEG: the demand adapter's boundary validates too — an out-of-range
	// priority records nothing.
	res = a.RecordDemand(Request{
		Card: fixtureCard, Owner: "demander",
		JobID: "job-wait2", Priority: 6, TTLSeconds: 300, OwnerPID: 1001,
	})
	if res.State != refusalKindOther {
		t.Errorf("RecordDemand(priority=6) = %q, want %q (rejected, never re-decided)", res.State, refusalKindOther)
	}
	if _, ok := recordedClaim(t, a, fixtureCard, "demander", "job-wait2"); ok {
		t.Error("an out-of-range demand priority recorded a claim: the boundary must reject, never repair")
	}
}

// TestClaimsKeepTheirAdmittedPriorities pins the priority-ordered waiting
// claims: two claims with different priorities each record their OWN admitted
// value (no defaulting) and the arbiter's wording — strictly lower number
// first (INV-arbiter-2/3) — orders the demand signal accordingly.
func TestClaimsKeepTheirAdmittedPriorities(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("holder", 3, 1000)); res.State != "granted" {
		t.Fatalf("holder = %q, want granted", res.State)
	}
	if res := a.Acquire(req("w-low", 5, 1001)); res.State == "granted" {
		t.Fatal("P5 waiter stole the card")
	}
	if res := a.Acquire(req("w-high", 2, 1002)); res.State == "granted" {
		t.Fatal("P2 waiter stole the card")
	}
	if c, ok := recordedClaim(t, a, fixtureCard, "w-low", "job-w-low"); !ok || c.Priority != 5 {
		t.Errorf("P5 claim = %+v ok=%v, want recorded at 5", c, ok)
	}
	if c, ok := recordedClaim(t, a, fixtureCard, "w-high", "job-w-high"); !ok || c.Priority != 2 {
		t.Errorf("P2 claim = %+v ok=%v, want recorded at 2", c, ok)
	}
	// The demand signal names the strictly-most-urgent claim first (P2 over P5).
	demand, ok := a.strongerDemand(fixtureCard, "holder", 3, a.now())
	if !ok || demand.Priority != 2 {
		t.Fatalf("strongerDemand = %+v ok=%v, want the P2 claim first", demand, ok)
	}
}
