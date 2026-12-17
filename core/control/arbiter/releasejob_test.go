package arbiter

// D5 (lane-a audit, 2026-11-01 — split lease-lifetime ownership, the live
// anomaly's root): the queue's OnTerminal hook drives ReleaseJob, which used to
// release every row whose acquire-time job_id matched the finishing job. But
// the warm-park admission holds ONE standing lease per entry ACROSS jobs — the
// row's job_id is the acquire-time job and never advances — so ANY terminal
// event for that id nuked the actor's standing lease mid-stream. The invariant
// core (this package's half): a job finishing must never release a lease the
// actor still owns for the warm window; a lease left behind by a dead or
// departed actor is released at job end. The actor's ownership is exactly
// INV-arbiter-8's liveness — a verified live identity still renewing.
//
// POS+NEG pairs: the warm-joined follow-up's lease survives its predecessor's
// terminal event and keeps renewing (POS); the parked (empty-job renewal)
// lease survives too (POS); a dead owner's lease is reaped at job end (POS);
// a heartbeat-stale owner's lease is reaped at job end (POS — the 2026-10-29
// zombie duty preserved); a terminal event naming another job changes nothing
// (NEG).

import (
	"testing"
	"time"
)

// TestReleaseJobSparesLiveStandingLease is the warm-park core and the audit's
// D5 proof: acquire for job A, job B warm-joins (a renewal naming the new job),
// job A's terminal event fires — and the standing lease survives, stays
// unreleased, keeps renewing, and stays visible in the status projection while
// B runs. On the old code ReleaseJob released the row and the status read went
// empty while the card worked.
func TestReleaseJobSparesLiveStandingLease(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("actor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	// The warm join: the follow-up job's renewal names a NEW job id (the
	// actor's activity clock) while the row keeps its acquire-time job id.
	hb := req("actor", 2, 1000)
	hb.JobID = "job-followup"
	if res := a.Renew(hb); res.State != "renewed" {
		t.Fatalf("warm-join renew = %q, want renewed", res.State)
	}

	a.ReleaseJob("job-actor") // the acquire-time job's terminal event

	row, ok, err := a.store.ownerState("actor")
	if err != nil || !ok {
		t.Fatalf("the actor's standing lease must survive its predecessor's job end, ok=%v err=%v", ok, err)
	}
	if row.released {
		t.Fatalf("the job terminal must not release the actor's standing lease, row=%+v", row)
	}
	// The actor's renewals continue (it still owns the lease).
	if res := a.Renew(hb); res.State != "renewed" {
		t.Fatalf("the owner's renewal after the job terminal = %q, want renewed", res.State)
	}
	// Status honesty: the lease is an open lease while the follow-up runs.
	leases, err := a.OpenLeases()
	if err != nil {
		t.Fatalf("OpenLeases: %v", err)
	}
	found := false
	for _, l := range leases {
		if l.LeaseID == "actor" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the standing lease must stay visible in the status projection, got %+v", leases)
	}
}

// TestReleaseJobSparesParkedLease is the paired warm-park state: the turn's end
// parks the lease with EMPTY-job renewals (the actor's idle hold). The job
// terminal still must not release it.
func TestReleaseJobSparesParkedLease(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("actor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	park := req("actor", 2, 1000)
	park.JobID = "" // the park's empty-job renewal
	if res := a.Renew(park); res.State != "renewed" {
		t.Fatalf("park renew = %q, want renewed", res.State)
	}

	a.ReleaseJob("job-actor")

	row, ok, err := a.store.ownerState("actor")
	if err != nil || !ok || row.released {
		t.Fatalf("the parked standing lease must survive the job end, ok=%v err=%v row=%+v", ok, err, row)
	}
}

// TestReleaseJobReapsDeadOwnerLeaseAtJobEnd is the zombie-duty positive: a
// lease left behind by a PROVABLY DEAD actor is released at job end (the row
// is reaped immediately — the release body's INV-arbiter-5/8 dead branch).
func TestReleaseJobReapsDeadOwnerLeaseAtJobEnd(t *testing.T) {
	t.Parallel()
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("actor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	liv.markGone(1000) // the actor's identity is gone

	a.ReleaseJob("job-actor")

	if _, ok, err := a.store.ownerState("actor"); err != nil || ok {
		t.Fatalf("a dead actor's lease must be reaped at job end, ok=%v err=%v", ok, err)
	}
}

// TestReleaseJobReapsHeartbeatStaleLeaseAtJobEnd is the paired dead path
// (INV-arbiter-8 (b)): an actor that stopped renewing past the heartbeat bound
// is provably dead — its lease is released at job end even though its PID is
// still alive.
func TestReleaseJobReapsHeartbeatStaleLeaseAtJobEnd(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("actor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	clk.advance(200 * time.Second) // past the 180s heartbeat bound, within the 900s TTL

	a.ReleaseJob("job-actor")

	if _, ok, err := a.store.ownerState("actor"); err != nil || ok {
		t.Fatalf("a heartbeat-stale lease must be reaped at job end, ok=%v err=%v", ok, err)
	}
}

// TestReleaseJobIgnoresOtherJobs is the NEG: a terminal event naming another
// job never touches this owner's lease.
func TestReleaseJobIgnoresOtherJobs(t *testing.T) {
	t.Parallel()
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("actor", 2, 1000)); res.State != "granted" {
		t.Fatalf("acquire = %q, want granted", res.State)
	}
	a.ReleaseJob("job-unrelated")
	row, ok, err := a.store.ownerState("actor")
	if err != nil || !ok {
		t.Fatalf("ownerState: ok=%v err=%v", ok, err)
	}
	if row.released {
		t.Fatalf("a terminal event for another job must leave this lease alone, row=%+v", row)
	}
}
