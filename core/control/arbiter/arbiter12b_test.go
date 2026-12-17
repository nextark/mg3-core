package arbiter

// INV-arbiter-12 host-lock lifecycle (gap closure) + INV-arbiter-11's durable
// refusal residue for host-lock refusals.
//
// The lock is DERIVED state (hostlock.go): held exactly while a live
// exclusion-class lease exists. This suite pins the whole state machine
// through the public Acquire/Release surface and the read-only Claimable
// report — set on an excluded grant, held (non-excluded admission refused on
// ALL cards with the named bucket), and CLEAR on every contract release
// condition, each with its POS+NEG pair:
//
//	hold:   excluded grant -> non-excluded refused host_lock (all cards)
//	clear:  lease release  -> admitted again           (POS) / held before (NEG)
//	clear:  owner death    -> lock free, admitted      (POS) / held before (NEG)
//	clear:  lease expiry   -> lock free, admitted      (POS) / held before (NEG)
//
// Plus: host-lock refusals record their waiting claim like every other named
// bucket (INV-arbiter-11 — it drives the cooloff and the demand accounting,
// live-owner-proofed), and the claim is keyed (client, job): a DIFFERENT job
// waiting behind its own owner's lease is real demand; the holder's own
// in-flight job is not.
//
// Same-card note (unchanged here, INV-arbiter-5): after a LIVE release the
// released holder's row remains the card's winner until its flip-hold unlocks,
// so a same-card fresh admission is barred with still_expiring — a different
// barrier with a different bucket. The host lock's own effect (admission on
// ALL cards) is what clears on release; that is asserted on the second card.

import (
	"testing"
	"time"
)

// reqUnit builds a Request on a card naming an explicit resident unit (the
// fakeHostram marks the excluded unit; anything else is ordinary). Unit is the
// host-RAM classification input (INV-arbiter-12) and the row's recorded unit.
func reqUnit(card, owner, unit string, prio, pid int) Request {
	return Request{
		Card:       card,
		Owner:      owner,
		Unit:       unit,
		Priority:   prio,
		TTLSeconds: 900,
		OwnerPID:   pid,
		JobID:      "job-" + owner,
		Reason:     "interactive",
	}
}

// armHostLock grants the excluded lease that holds the host lock (POS setup
// used by every case below) and fails the test if the grant does not land.
func armHostLock(t *testing.T, a *Arbiter) {
	t.Helper()
	if res := a.Acquire(req("excl", 3, 1000)); res.State != "granted" {
		t.Fatalf("excluded grant must succeed, got %q", res.State)
	}
}

// TestINV12HostLockHeldWhileExcludedLeaseLive is the HELD pair: while a live
// exclusion-class lease exists the derived lock reads held and a non-excluded
// admission is refused on ALL cards with the named host-lock bucket (the wire
// refusal reports host_ram_busy — never another borrower). NEG: with no
// excluded lease live the lock reads free and admission is not blocked.
func TestINV12HostLockHeldWhileExcludedLeaseLive(t *testing.T) {
	a, clk, _, vr, hs := newArb(t, false)
	hs.excluded("model-coding")
	vr.free[thirdCard] = 50000

	// NEG (before): no excluded lease exists — the lock reads free and a
	// non-excluded admission on another card is not blocked.
	if got := a.hostLockHolder(clk.now()); got != "" {
		t.Fatalf("with no excluded lease the host lock must read free, got holder %q", got)
	}
	if res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 2, 1001)); res.State != "granted" {
		t.Fatalf("non-excluded admission with no exclusion live must grant, got %q", res.State)
	}

	// POS (held): the excluded grant arms the derived lock.
	armHostLock(t, a)
	rep := a.Claimable(fixtureCard)
	if !rep.Reported || !rep.HostRAM.Held || rep.HostRAM.HeldBy != "excl" {
		t.Fatalf("held host lock = %+v, want held by excl", rep.HostRAM)
	}

	// NEG (while held): non-excluded admission is refused on EVERY card with
	// the named bucket; the refusal names host admission (host_ram_busy),
	// never another borrower, and carries the named retry window.
	for _, card := range []string{fixtureCard, thirdCard} {
		res := a.Acquire(reqUnit(card, "plain2", "model-coding-4", 1, 1002))
		if res.State != refusalKindHostLock {
			t.Fatalf("non-excluded admission on %s while the exclusion is live = %q, want %q", card, res.State, refusalKindHostLock)
		}
		if res.Refusal == nil || res.Refusal.Message != "host_ram_busy" {
			t.Fatalf("host-lock refusal must report host_ram_busy (never another borrower), got %+v", res.Refusal)
		}
		if res.RetryAfter != retryHostLockSecs*time.Second {
			t.Fatalf("host-lock retry hint = %v, want %v (whole seconds)", res.RetryAfter, retryHostLockSecs*time.Second)
		}
	}

	// POS (re-entry): the exclusion holder's own re-acquire is an admit (the
	// lock never blocks its own holder) — unchanged by the derivation.
	bounds, _ := a.reg.CardArbiterBounds(fixtureCard)
	if got, _ := a.hostLockAcquire(newLeaseState(fixtureCard, clk.now(), a.checkerFor(fixtureCard)), req("excl", 3, 1000), nil, bounds); got != "" {
		t.Fatalf("re-acquiring by the same excluded owner must admit, got %q", got)
	}
}

// TestINV12ReleaseClearsHostLock is the lease-release clear path (POS+NEG):
// the holder's Release — which the caller issues after its positive drain
// proof (INV-execution-4/6 "drain proving the host-RAM release") — frees the
// lock and non-excluded admission is ADMITTED again. NEG: while held it was
// refused (the same request, before the release).
func TestINV12ReleaseClearsHostLock(t *testing.T) {
	a, clk, _, vr, hs := newArb(t, false)
	hs.excluded("model-coding")
	vr.free[thirdCard] = 50000
	armHostLock(t, a)

	// NEG (while held): the cross-card non-excluded admission is refused.
	if res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 2, 1001)); res.State != refusalKindHostLock {
		t.Fatalf("non-excluded admission while held = %q, want %q", res.State, refusalKindHostLock)
	}

	// The exclusion holder releases its lease.
	if res := a.Release(req("excl", 3, 1000)); res.State != "released" {
		t.Fatalf("exclusion holder release = %q, want released", res.State)
	}

	// POS (cleared): the lock reads free and the SAME non-excluded request is
	// admitted again on the other card.
	if got := a.hostLockHolder(clk.now()); got != "" {
		t.Fatalf("released lease must not hold the host lock, got holder %q", got)
	}
	if rep := a.Claimable(fixtureCard); rep.HostRAM.Held {
		t.Fatalf("released lease must read free in the report, got %+v", rep.HostRAM)
	}
	if res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 2, 1001)); res.State != "granted" {
		t.Fatalf("non-excluded admission after the release must be admitted again, got %q", res.State)
	}

	// POS (same card): the host-lock refusal name is gone AND the released holder
	// is a non-competitor (F1) — a deferred-restore row with no open flip-hold
	// does not bar a fresh grant. The card's resident is loaded, so the ported
	// resident-flip protocol runs first: the acquire ships the resident's stop
	// (busy + the stop grant) and the completing retry takes the card.
	res := a.Acquire(reqUnit(fixtureCard, "plain3", "model-coding-4", 1, 1002))
	if res.State == "busy" && res.Grant != nil {
		a.disarmResident(fixtureCard) // the instructed stop lands
		res = a.Acquire(reqUnit(fixtureCard, "plain3", "model-coding-4", 1, 1002))
	}
	if res.State != "granted" {
		t.Fatalf("same-card admission after a live release = %q, want granted (host-lock cleared; released row is a non-competitor)", res.State)
	}
}

// TestINV12OwnerDeathClearsHostLock is the verified-death clear path
// (POS+NEG): the recorded owner identity no longer matching the live process
// (INV-arbiter-1/8) is a lease end — the lock reads free and non-excluded
// admission is granted. NEG: while the owner is live the lock is held.
func TestINV12OwnerDeathClearsHostLock(t *testing.T) {
	a, clk, liv, vr, hs := newArb(t, false)
	hs.excluded("model-coding")
	vr.free[thirdCard] = 50000
	armHostLock(t, a)

	// NEG (alive): held.
	if got := a.hostLockHolder(clk.now()); got != "excl" {
		t.Fatalf("live excluded lease must hold the lock, got holder %q", got)
	}

	// The holder dies (its PID is gone / reused: the recorded identity no
	// longer matches the live process).
	liv.markGone(1000)

	// POS (cleared): the derived lock reads free immediately — death is a
	// lease end whether or not the row has been reaped yet.
	if got := a.hostLockHolder(clk.now()); got != "" {
		t.Fatalf("dead excluded lease must not hold the host lock, got holder %q", got)
	}
	if res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 2, 1001)); res.State != "granted" {
		t.Fatalf("non-excluded admission after owner death must be granted, got %q", res.State)
	}
}

// TestINV12LeaseExpiryClearsHostLock is the TTL-expiry clear path (POS+NEG):
// a lease beyond its bounded TTL is expired, not an open-ended grant
// (INV-arbiter-9), so it cannot hold the lock even with its owner still live.
// NEG: within the TTL the lock is held.
func TestINV12LeaseExpiryClearsHostLock(t *testing.T) {
	a, clk, _, vr, hs := newArb(t, false)
	hs.excluded("model-coding")
	vr.free[thirdCard] = 50000
	armHostLock(t, a) // TTLSeconds 900 -> expiry at t0+900

	// NEG (within TTL): held.
	clk.advance(60 * time.Second)
	if got := a.hostLockHolder(clk.now()); got != "excl" {
		t.Fatalf("lease within its TTL must hold the lock, got holder %q", got)
	}

	// POS (expired): past the bounded TTL the lease is expired and the lock
	// reads free, owner still live.
	clk.advance(841 * time.Second) // t0+901 > t0+900
	if got := a.hostLockHolder(clk.now()); got != "" {
		t.Fatalf("expired lease must not hold the host lock, got holder %q", got)
	}
	if res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 2, 1001)); res.State != "granted" {
		t.Fatalf("non-excluded admission after lease expiry must be granted, got %q", res.State)
	}
}

// TestINV12HostLockRefusalRecordsWaitingClaim is the durable-refusal-residue
// pair (INV-arbiter-11): a host-lock refusal records its (client, job) waiting
// claim like every other named bucket — the claim is the cooloff evidence and,
// live-owner-proofed, the demand accounting. POS: the claim lands and the
// claimable view counts it when its owner carries a live exclusion-class
// identity (real lease activity — an earlier excluded grant of its own). NEG:
// the same claim is not authority when the owner's identity is unproven (PID
// gone) or carries no row at all. Expiry semantics are unchanged: the claim
// expires under the refusal-freshness window and then reads none.
func TestINV12HostLockRefusalRecordsWaitingClaim(t *testing.T) {
	a, clk, _, vr, hs := newArb(t, false)
	hs.excluded("model-coding")
	vr.free[thirdCard] = 50000

	// The demand holder's identity is real lease activity: its own excluded
	// grant (which arms the lock), then its release — the row persists as the
	// flip-hold anchor with the recorded identity, exactly the lease records
	// a demand holder carries (the typed row's facts are the ledger's own
	// records, never seeded).
	if res := a.Acquire(reqOn(thirdCard, "w", 3, 1001)); res.State != "granted" {
		t.Fatalf("demand holder identity grant = %q, want granted", res.State)
	}
	if res := a.Release(reqOn(thirdCard, "w", 3, 1001)); res.State != "released" {
		t.Fatalf("demand holder release = %q, want released", res.State)
	}
	// A second excluded owner takes the lock on the fixture card.
	armHostLock(t, a)

	// The host-lock refusal: w's excluded request is blocked by the held lock.
	res := a.Acquire(reqUnit(fixtureCard, "w", "model-coding", 2, 1001))
	if res.State != refusalKindHostLock {
		t.Fatalf("blocked exclusion admission = %q, want %q", res.State, refusalKindHostLock)
	}

	// POS: the durable (client, job) claim landed and is the cooloff evidence.
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 1 || claims[0].ClaimID != claimID("w", "job-w") {
		t.Fatalf("host-lock refusal must record its (client, job) waiting claim, got %+v", claims)
	}
	rep := a.Claimable(fixtureCard)
	if rep.Cooloff.State != StateActive {
		t.Fatalf("host-lock refusal claim must be the cooloff evidence, got %+v", rep.Cooloff)
	}
	// POS (live-owner-proofed): the claim's owner carries a live
	// exclusion-class identity, so the demand accounting counts it.
	if rep.HostRAM.Queued != 1 {
		t.Fatalf("host-RAM queued demand = %d, want 1 (the live-owner-proofed claim)", rep.HostRAM.Queued)
	}

	// NEG (unproven owner): the recorded identity is no longer a live process
	// — unproven demand is not authority (INV-arbiter-12), never counted.
	live := a.liveness.(*fakeLiveness)
	live.markGone(1001)
	if rep = a.Claimable(fixtureCard); rep.HostRAM.Queued != 0 {
		t.Fatalf("host-RAM queued demand = %d after the owner died, want 0 (unproven demand is not authority)", rep.HostRAM.Queued)
	}

	// NEG (unknown owner): a claim whose owner carries no row at all is
	// unknown demand — not authority. (Produced by a real host-lock refusal,
	// not a hand-seeded row: an owner with no lease activity is exactly the
	// claimant this is.)
	delete(live.gone, 1001) // the recorded identity is a live process again
	if res := a.Acquire(reqUnit(fixtureCard, "ghost", "model-coding-4", 1, 1005)); res.State != refusalKindHostLock {
		t.Fatalf("ghost exclusion admission = %q, want %q", res.State, refusalKindHostLock)
	}
	if rep = a.Claimable(fixtureCard); rep.HostRAM.Queued != 1 {
		t.Fatalf("host-RAM queued demand = %d, want 1 (unknown demand is not authority)", rep.HostRAM.Queued)
	}

	// Expiry semantics unchanged (POS->NEG): the claim expires under the
	// refusal-freshness window (120s in the fixture) and then reads none —
	// the cooloff disappears with it.
	clk.advance(121 * time.Second)
	rep = a.Claimable(fixtureCard)
	if rep.Cooloff.State != StateNone {
		t.Fatalf("expired claim cooloff = %+v, want none (expiry semantics unchanged)", rep.Cooloff)
	}
	if rep.HostRAM.Queued != 0 {
		t.Fatalf("host-RAM queued demand = %d after expiry, want 0", rep.HostRAM.Queued)
	}
}

// TestINV11WaitingJobDemandBehindOwnLeaseIsRecorded pins the (client, job)
// keying of the durable refusal residue (INV-arbiter-11) — the shape the
// demand ledger's carrier depends on. The the original rule (mg3.bak
// arbiter.py:822-824, 2026-10-31): the holder's own live lease is
// IDEMPOTENTLY re-acquired ("held", reused:True) for any job — the actor
// resumes its own card and is never self-refused (the post-restart ghost-row
// wedge). POS: a DIFFERENT OWNER waiting behind the live lease is real
// waiting demand and records its claim. And the claim's cancel (Release
// naming that job) withdraws ONLY the claim — it never ends the holder's
// lease (INV-arbiter-11 terminal per (client, job)).
func TestINV11WaitingJobDemandBehindOwnLeaseIsRecorded(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("grant h: %q", res.State)
	}

	// NEG: the holder's own re-request (same job AND a different job) is the
	// the original's idempotent re-acquire — granted, and never waiting demand.
	own := req("h", 2, 1000)
	own.JobID = "job-h-2"
	for _, r := range []Request{req("h", 2, 1000), own} {
		if res := a.Acquire(r); res.State != "granted" {
			t.Fatalf("own-lease re-acquire = %q, want granted (the original's held/reused:True)", res.State)
		}
	}
	if claims, _ := a.store.waitClaims(fixtureCard, clk.now(), 0); len(claims) != 0 {
		t.Fatalf("the holder's own re-acquire is not waiting demand, got %+v", claims)
	}

	// POS: a DIFFERENT OWNER's job behind the live lease is real demand.
	other := req("w", 2, 1002)
	other.JobID = "job-w-1"
	if res := a.Acquire(other); res.State != refusalKindPriorityLow {
		t.Fatalf("waiting job behind a live lease = %q, want %q", res.State, refusalKindPriorityLow)
	}
	claims, err := a.store.waitClaims(fixtureCard, clk.now(), 0)
	if err != nil || len(claims) != 1 || claims[0].JobID != "job-w-1" {
		t.Fatalf("the waiting job's claim must be recorded, got %+v (err %v)", claims, err)
	}

	// The claim's own cancel withdraws exactly that (client, job) — and does
	// NOT release the holder's lease (a job's demand canceling is not its
	// owner's lease ending).
	if res := a.Release(other); res.State == "released" {
		// expected shape: the claim cancels; the holder's lease stays.
	}
	claims, _ = a.store.waitClaims(fixtureCard, clk.now(), 0)
	for _, c := range claims {
		if !c.Withdrawn {
			t.Fatalf("the claim cancel must withdraw the waiting demand, still live: %+v", c)
		}
	}
	rows, _ := a.store.holdersOnCard(fixtureCard)
	if len(rows) != 1 {
		t.Fatalf("the claim cancel must NOT end the holder's lease, holders=%d", len(rows))
	}
}
