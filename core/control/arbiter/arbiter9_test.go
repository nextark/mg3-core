package arbiter

// INV-arbiter-9: Lease TTL is bounded by a configured minimum and maximum; a
// lease beyond its TTL is expired, not an open-ended grant. The fixture card
// bounds are min_ttl=30s, max_ttl=7200s. boundedTTL clamps a requested TTL into
// [min,max] (and treats a non-positive request as the minimum), so a grant
// never carries an open-ended TTL.
//
// Reachability: the grant and renew paths both call boundedTTL and report the
// clamped TTLSeconds on the Result, so every clamp below is observable through
// the public Acquire/Renew surface, plus a white-box unit on boundedTTL itself.

import (
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// TestINV9GrantBoundedAboveMax is the positive: a request for a TTL far beyond
// the max is clamped to the configured maximum — the lease is not open-ended.
func TestINV9GrantBoundedAboveMax(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	r := req("h", 2, 1000)
	r.TTLSeconds = 1_000_000
	res := a.Acquire(r)
	if res.State != "granted" {
		t.Fatalf("grant must succeed, got %q", res.State)
	}
	if res.TTLSeconds != 7200 {
		t.Fatalf("grant TTL beyond max must be clamped to 7200, got %d", res.TTLSeconds)
	}
}

// TestINV9GrantBoundedBelowMin is the paired positive: a request below the
// minimum is clamped up to the configured minimum (30s).
func TestINV9GrantBoundedBelowMin(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	r := req("h", 2, 1000)
	r.TTLSeconds = 5
	res := a.Acquire(r)
	if res.State != "granted" {
		t.Fatalf("grant must succeed, got %q", res.State)
	}
	if res.TTLSeconds != 30 {
		t.Fatalf("grant TTL below min must be clamped to 30, got %d", res.TTLSeconds)
	}
}

// TestINV9GrantWithinBoundsPreserved is the paired positive for a normal TTL
// within [30,7200]: it is preserved unchanged on the grant.
func TestINV9GrantWithinBoundsPreserved(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	r := req("h", 2, 1000)
	r.TTLSeconds = 900
	res := a.Acquire(r)
	if res.State != "granted" {
		t.Fatalf("grant must succeed, got %q", res.State)
	}
	if res.TTLSeconds != 900 {
		t.Fatalf("grant TTL within bounds must be preserved (900), got %d", res.TTLSeconds)
	}
}

// TestINV9RenewWithinBoundsSucceeds is the paired positive for renewal: a
// renewal within bounds succeeds and refreshes the TTL within bounds (it is the
// drive that keeps a lease from expiring before max_ttl).
func TestINV9RenewWithinBoundsSucceeds(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	r := req("h", 2, 1000)
	r.TTLSeconds = 1_000_000
	res := a.Renew(r)
	if res.State != "renewed" {
		t.Fatalf("renew must succeed, got %q", res.State)
	}
	if res.TTLSeconds != 7200 {
		t.Fatalf("renew TTL beyond max must be clamped to 7200, got %d", res.TTLSeconds)
	}
}

// TestINV9BoundedTTLUnits is the white-box positive on the clamp helper: a
// non-positive request falls back to the minimum, an over-max request caps at
// the maximum, and an under-min request rises to the minimum.
func TestINV9BoundedTTLUnits(t *testing.T) {
	bounds := config.ArbiterBounds{MinTTL: 30, MaxTTL: 7200}
	if got := boundedTTL(0, bounds); got != 30 {
		t.Fatalf("non-positive TTL must clamp to min (30), got %d", got)
	}
	if got := boundedTTL(-5, bounds); got != 30 {
		t.Fatalf("negative TTL must clamp to min (30), got %d", got)
	}
	if got := boundedTTL(100000, bounds); got != 7200 {
		t.Fatalf("TTL beyond max must clamp to 7200, got %d", got)
	}
	if got := boundedTTL(10, bounds); got != 30 {
		t.Fatalf("TTL below min must clamp to 30, got %d", got)
	}
	if got := boundedTTL(3600, bounds); got != 3600 {
		t.Fatalf("TTL within bounds must be preserved (3600), got %d", got)
	}
}
