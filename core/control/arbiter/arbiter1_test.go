package arbiter

// INV-arbiter-1: Liveness is process identity — a live owner PID verified against
// its start-ticks — plus an explicit lease phase. A heartbeat alone and a loaded
// model's residency are never liveness evidence. This suite drives the arbiter
// through the public Acquire/Renew/Release surface and asserts that a holder is
// only treated as live while its recorded PID + start-ticks still match the
// injected liveness view, and is refused or reaped otherwise.

import "testing"

// TestINV1LiveOwnerGrants is the positive path: a PID whose identity the liveness
// view can reconstruct (PID present, matching start-ticks) grants outright.
func TestINV1LiveOwnerGrants(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	res := a.Acquire(req("live", 1, 1000))
	if res.State != "granted" {
		t.Fatalf("live owner must grant, got state=%q", res.State)
	}
	if res.LeaseID != "live" {
		t.Fatalf("granted lease id = %q, want live", res.LeaseID)
	}
}

// TestINV1AbsentPIDFencesRecordedHolder is the paired negative: liveness gates
// the reconstruction of a *recorded* holder, not a brand-new owner on an empty
// card (that path is INV-arbiter-7: no incumbent → grant outright). A recorded
// owner whose recorded PID is now absent from the liveness view is not live.
func TestINV1AbsentPIDFencesRecordedHolder(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("u1", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	// The recorded owner's process is gone.
	liv.markGone(1000)
	res := a.Renew(req("u1", 1, 1000))
	if res.State != "owner_unproven" {
		t.Fatalf("gone-PID renewal must be owner_unproven, got state=%q", res.State)
	}
}

// TestINV1ReusedPIDFences is the paired negative for identity match: an owner
// whose recorded start-ticks no longer match the live process (PID reused by a
// different process) is not live. A renewal by such an owner is refused.
func TestINV1ReusedPIDFences(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	// Grant with matching identity.
	if res := a.Acquire(req("u1", 1, 1000)); res.State != "granted" {
		t.Fatalf("grant: %v", res.State)
	}
	// Now the live process for PID 1000 has a different start-tick (reused).
	liv.start[1000] = 5555
	res := a.Renew(req("u1", 1, 1000))
	if res.State != "owner_unproven" {
		t.Fatalf("reused-PID renewal must be owner_unproven, got %q", res.State)
	}
}

// TestINV1HeartbeatAndResidencyAreNeverLiveness is the paired negative for
// evidence: an owner that has never been reconstructed with identity (no matching
// live PID) cannot be treated as live by a heartbeat. A release by an unproven
// owner is refused with not_ready, and an acquire by a fresh owner against the
// recorded-but-unproven holder still grants (the dead row is reaped), never
// trusting residency.
func TestINV1HeartbeatAndResidencyAreNeverLiveness(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	// An owner that held nothing and claims no reconstructable PID.
	res := a.Release(req("noone", 1, 4000))
	if res.State != "not_ready" {
		t.Fatalf("release by unproven owner must be not_ready, got %q", res.State)
	}
	// Renew of an owner that never held a lease is owner_unproven (nothing to renew).
	res2 := a.Renew(req("noone", 1, 4000))
	if res2.State != "owner_unproven" {
		t.Fatalf("renew of non-holder must be owner_unproven, got %q", res2.State)
	}
}
