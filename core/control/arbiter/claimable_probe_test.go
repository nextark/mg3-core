package arbiter

// A5 (2026-11-25): the arbiter's display read probes
// outside its lock, once per request. Before A5, Claimable(card) ran the
// excluded-runtime residency probe (loadedExcludedRuntime — a systemctl fork,
// bound 5 s) UNDER a.mu, once per card: a hung probe stalled every grant
// behind a display read (the 18:17 lock-up class), and a N-card overview paid
// for N probes of a fact that does not depend on the card. The claimable
// path now runs ONE ClaimableAll per request: the store reads and the
// host-lock holder scan happen in a single lock hold, the residency probe is
// asked at most once and NEVER under the lock, and each distinct host owner
// is proven live once per hold (ownerLiveMemo), not once per standing claim.
//
// The pins:
//   (1) while a fake probe blocks inside ClaimableAll, Responsive() returns:
//       the lock is not held while the probe runs;
//   (2) one ClaimableAll of a card whose standing claims name two live
//       distinct owners calls the liveness seam once per owner (the old
//       per-claim loop called it once per claim);
//   (3) Claimable(card) — the per-card wrapper the other callers keep —
//       answers exactly what ClaimableAll answers for that card.

import (
	"testing"
	"time"
)

// TestClaimableAllProbeBlockingDoesNotBlockResponsive pins (1): a residency
// probe that blocks inside ClaimableAll must not hold a.mu, so Responsive
// (the control's stall-watch liveness probe) returns while the probe is in
// flight. On the old code the probe ran under the lock, so a blocked probe
// starved Responsive — the 18:17 lock-up.
func TestClaimableAllProbeBlockingDoesNotBlockResponsive(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	probeStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	a.SetExcludedResidencyProbe(func() (string, error) {
		probeStarted <- struct{}{}
		<-release
		return "excluded-peer", nil
	})

	done := make(chan struct{})
	var all map[string]ClaimableReport
	go func() {
		defer close(done)
		// No lease holds the host lock (the fixture arbiter is clean), so
		// this view needs the residency answer and asks the probe.
		all = a.ClaimableAll()
	}()
	<-probeStarted
	// The probe is in flight, OUTSIDE the lock: Responsive (an empty
	// critical section) must return now. On the old code it would block
	// until the probe finished — the starved grant.
	resp := make(chan struct{})
	go func() { a.Responsive(); close(resp) }()
	select {
	case <-resp:
	case <-time.After(2 * time.Second):
		t.Fatal("Responsive did not return while the residency probe was blocked: the display read held a.mu during the probe (the 18:17 lock-up)")
	}
	close(release)
	<-done
	// The probe answer actually reached the report (the probe was asked —
	// once — and its result filled the cards), not silently skipped.
	if rep, ok := all[fixtureCard]; !ok || !rep.Reported || !rep.HostRAM.Held || rep.HostRAM.HeldBy != "excluded-peer" {
		t.Fatalf("the blocked probe's answer did not reach the report: fixtureCard = %+v, want Held by excluded-peer", all[fixtureCard])
	}
}

// TestClaimableAllProvesEachDistinctOwnerOnce pins (2) and (3): the queue's
// standing claims on a card all have one owner, so each owner's row plus
// live proof is read ONCE per call (A5/K1 — the old per-claim loop cost
// 3.9 ms per card offline for 120 claims against 0.09 ms with none). The
// liveness seam counts its reads; two claims per owner means the old loop
// made 4 reads and the memoized path makes 2. The queued answer still
// counts every claim whose owner is live and excluded.
func TestClaimableAllProvesEachDistinctOwnerOnce(t *testing.T) {
	t.Parallel()
	a, clk, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	// Two live distinct owners, each standing TWO claims on the fixture card.
	seedExcludedOwnerRow(t, a, clk, "owner-a", "excluded-runtime-125b", 1000, 999)
	seedExcludedOwnerRow(t, a, clk, "owner-b", "excluded-runtime-125b", 1001, 888)
	for _, owner := range []string{"owner-a", "owner-b"} {
		for _, id := range []string{"1", "2"} {
			if err := a.store.insertClaim(fixtureCard, waitClaim{
				ClaimID: "c:" + owner + ":" + id, OwnerID: owner, ClientID: owner,
				Priority: 1, CreatedAt: clk.now(), WaitStart: clk.now(),
			}); err != nil {
				t.Fatalf("seed claim %s/%s: %v", owner, id, err)
			}
		}
	}
	counting := &countingLiveness{fakeLiveness: a.liveness.(*fakeLiveness)}
	a.liveness = counting

	all := a.ClaimableAll()
	rep, ok := all[fixtureCard]
	if !ok || !rep.Reported {
		t.Fatalf("ClaimableAll has no reported entry for the fixture card: %+v", all)
	}
	if rep.HostRAM.Queued != 4 {
		t.Fatalf("HostRAM.Queued = %d, want 4 (both owners' two claims each are live exclusion demand)", rep.HostRAM.Queued)
	}
	// The holder scan (hostLockHolder) proves the two live EXCLUDED lease
	// rows' owners once each (2 reads — per ROW, as it always has), and the
	// claim loop's owner proof is memoized per owner: 2 claims per owner
	// cost 2 reads, not 4. Total: 4. The old per-claim loop made 6 (2 for
	// the scan + 4 per claim).
	if got := counting.reads(); got != 4 {
		t.Fatalf("one ClaimableAll made %d liveness reads for a 2-row holder scan + 4 claims on 2 owners, want 4 (the claim loop must prove each owner once; the old per-claim loop made 6)", got)
	}
	// (3) the per-card wrapper (the other callers' surface) agrees with the
	// all-cards call for its card.
	if got := a.Claimable(fixtureCard).HostRAM.Queued; got != 4 {
		t.Fatalf("Claimable(%s).HostRAM.Queued = %d, want 4 (the wrapper must agree with ClaimableAll)", fixtureCard, got)
	}
}

// countingLiveness counts the liveness seam's StartTicks reads (one per
// owner-proof in the old per-claim loop; one per distinct owner under A5's
// memo). It wraps the fixture fake so the live PIDs and the gone-PID rule
// stand unchanged.
type countingLiveness struct {
	*fakeLiveness
	calls int
}

func (c *countingLiveness) StartTicks(pid int) (int64, error) {
	c.calls++
	return c.fakeLiveness.StartTicks(pid)
}

func (c *countingLiveness) reads() int { return c.calls }
