package arbiter

import (
	"testing"
)

// A6 pin : one decision reads each host fact once.
//
// Setup (the ledger host, INV-arbiter-13): a live an excluded runtime lease holds the host
// lock (fixtureCard, the excluded runtime, 30 GiB measured). Two standing
// external claims (the render queue's demand records) wait on the FREE card
// (thirdCard), each declaring an 18 GiB need the host REFUSES (it does not
// fit beside an excluded runtime). The render request (thirdCard, 18 GiB, weaker P3) would
// be barred by those stronger P2 claims — EXCEPT the handoff walk asks each
// the FULL host decision (hostRefusesClaim -> hostRAMDecide, which runs the
// residency probe and the ledger's /proc reads), and a claim the host refuses
// bars nothing (A-idle3). That is the K1 fan-out: without the memo, every
// per-claim walk re-forks the host facts the decision's own walk already
// asked — the residency probe 3x per host decision alone (heldCardHolder,
// then directly, then inside buildLedger — the brief's named triple), so 9
// forks per decision with two claims.
//
// Inside one lock hold the arbiter never changes the host (it only decides; a
// stop runs in its own goroutine after the lock is released, evict), so a host
// fact has one answer per hold. The memo (beginHold, cleared at every take of
// a.mu) makes the per-claim walks pay zero: each probe is asked at most ONCE
// per key per decision.
func TestOneDecisionAsksEachHostProbeOncePerKey(t *testing.T) {
	t.Parallel()
	f := newLedgerArb(t, reserve4)
	// an excluded runtime (the excluded runtime) holds the host lock on the fixture card;
	// the render demand stands on the free third card.
	f.grantProfileS(t, 2, 30*gib)
	f.avail = 25 * gib // after an excluded runtime: 17 GiB available; the 18 GiB claims do not fit
	f.extUp = false

	var resCalls, upCalls, availCalls int
	a := f.a
	origRes := func() (string, error) { return f.unitUp, nil }
	a.SetExcludedResidencyProbe(func() (string, error) { resCalls++; return origRes() })
	a.SetExternalEviction(func() (bool, error) {
		upCalls++
		return f.extUp, nil
	}, func() {})
	a.SetHostRAMProbe(HostRAMProbe{
		Available: func() (int64, error) {
			availCalls++
			return f.avail, nil
		},
		Anon: func(unit string) (int64, error) {
			if n, ok := f.anon[unit]; ok {
				return n, nil
			}
			return 0, errProbe
		},
		ExternalAnon: func() (int64, error) { return f.extAnon, nil },
	})

	// The two standing external claims on the free card: P2 (stronger than the
	// request's P3), unit-less, each declaring an 18 GiB need the host
	// refuses (17 GiB available beside an excluded runtime) — so each costs a full host
	// decision in the handoff walk (the fan-out), and neither bars.
	now := f.clk.now()
	for _, job := range []string{"job-c1", "job-c2"} {
		owner := "gpu-persona-a-" + job[5:]
		if err := a.store.insertClaim(thirdCard, waitClaim{
			ClaimID: claimID(owner, job), OwnerID: owner, ClientID: owner, JobID: job,
			Unit: "", Priority: 2, CreatedAt: now, WaitStart: now, HostRAMBytes: 18 * gib,
		}); err != nil {
			t.Fatal(err)
		}
	}

	res0, up0, avail0 := resCalls, upCalls, availCalls
	req := render(thirdCard, "gpu-persona-a-r", "job-r", 3, 15*gib)
	if res := a.Acquire(req); res.State != "granted" {
		t.Fatalf("the render beside a host that refuses its claim = %q (%+v), want granted (the refused claims bar nothing, A-idle3)", res.State, res.Refusal)
	}
	if resCalls-res0 != 1 {
		t.Errorf("residency reads = %d, want 1 (once per decision; old code: the decision's own walk pays it 3x — heldCardHolder, directly, buildLedger — and each claim's walk 3x more: 9 with two claims)", resCalls-res0)
	}
	if upCalls-up0 > 1 {
		t.Errorf("external-up reads = %d, want at most 1 (once per decision; old: one per buildLedger)", upCalls-up0)
	}
	if availCalls-avail0 != 1 {
		t.Errorf("MemAvailable reads = %d, want 1 (once per decision; old: 3, one per buildLedger)", availCalls-avail0)
	}

	// A second decision is a NEW lock hold: the memo belongs to one decision,
	// so the host facts re-fire (a host that changed in between is re-read). A
	// fresh owner's render re-runs the host decision (hostRAMDecide at the
	// top of every acquire), so the MemAvailable read is asked again — exactly
	// once, not cached from the first hold.
	if a.Acquire(render(thirdCard, "gpu-persona-a-s", "job-s", 3, 15*gib)).State == "other" {
		t.Fatal("the second render answered the unknown-bucket; the hold should have run the host decision")
	}
	if availCalls-avail0 != 2 {
		t.Errorf("after the second decision MemAvailable reads = %d, want 2 (one per hold — the memo is per-hold, never across holds)", availCalls-avail0)
	}
}
