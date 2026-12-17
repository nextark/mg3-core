package arbiter

// INV-arbiter-4: A flip (start of a resident model over a surrendered holder) is
// an event requiring live backing: a live owner PID (PID + start-ticks verified)
// or a non-empty active_job_id. Unknown or unbacked authority fences with
// holder_unproven; the holder's slot is never taken for a request the arbiter
// cannot reconstruct.
//
// Reachability: a grant-over-yield (flip) is not reachable through the public
// Acquire surface — a reconstructed holder always reports an open cooperative
// yield window first, so a strictly-stronger requester is told "still_expiring"
// before the backing rule runs (see grant.go's yield gate preceding flipBacked).
// This suite therefore asserts the backing rule itself (flipBacked) as a
// white-box predicate, plus the reachable "grant outright on an empty card"
// positive that never requires backing.

import "testing"

// TestINV4LivePIDBacks is the positive: a live owner PID verifies as backing,
// so a flip-backed request carries live backing (INV-arbiter-4).
func TestINV4LivePIDBacks(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	backed, err := a.flipBacked(req("h", 3, 1000))
	if err != nil || !backed {
		t.Fatalf("live owner PID must back a flip, got backed=%v err=%v", backed, err)
	}
}

// TestINV4LiveJobBacks is the paired positive for the active_job_id fallback: a
// request with no PID but a non-empty active_job_id is backed (INV-arbiter-4).
func TestINV4LiveJobBacks(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	req := req("h", 3, 0)
	req.JobID = "job-abc"
	backed, err := a.flipBacked(req)
	if err != nil || !backed {
		t.Fatalf("non-empty active_job_id must back a flip, got backed=%v err=%v", backed, err)
	}
}

// TestINV4DeadPIDUnbacked is the paired negative: a gone PID fails identity
// verification and is not backing (INV-arbiter-4, INV-arbiter-1).
func TestINV4DeadPIDUnbacked(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	liv.markGone(1000)
	backed, err := a.flipBacked(req("h", 3, 1000))
	if err == nil || backed {
		t.Fatalf("gone PID must not back a flip, got backed=%v err=%v", backed, err)
	}
}

// TestINV4NoBackingsIsUnbacked is the paired negative: neither a live PID nor a
// job id — no backing at all — fences (INV-arbiter-4).
func TestINV4NoBackingsIsUnbacked(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	req := req("h", 3, 0)
	req.JobID = ""
	backed, err := a.flipBacked(req)
	if err != nil || backed {
		t.Fatalf("empty PID and job must not back a flip, got backed=%v err=%v", backed, err)
	}
}

// TestINV4EmptyCardGrantsWithoutBacking is the paired reachable positive: a
// grant on an empty card needs no backing at all — the card is loaded outright,
// not flipped. The backing gate only applies to a flip over a surrendered holder
// (INV-arbiter-4), which is unreachable through the public API; the reachable
// grant-over-empty-card path proves the backing rule does not wrongly fence it.
func TestINV4EmptyCardGrantsWithoutBacking(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	// No PID, no job, on an empty card.
	if res := a.Acquire(req("fresh", 3, 0)); res.State != "granted" {
		t.Fatalf("grant on empty card must succeed without backing, got %q", res.State)
	}
	if res := a.Acquire(req("fresh", 3, 0)); res.LeaseID != "fresh" {
		t.Fatalf("granted lease id = %q, want fresh", res.LeaseID)
	}
}
