package lifecycle

// The bounded staleness adjudication of open-ownership-claim evidence
// (ClaimEvidenceTTL / ClaimsReaper, switchtransaction.go): a claim whose
// terminal can no longer be pending is stale evidence — reaped BY NAME with
// loud typed evidence, never a silent drop, and never a permanent
// switch_unresolved_ownership freeze (the 2026-10-30 remote-device-a class, where
// one claim whose terminal never landed refused every later switch until
// process restart). Behavior, not mock configuration: the adjudicator is
// driven through the Switcher's own authorize path with a fake clock.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/device"
)

// claimsClock is the test's injected monotonic-ish clock (banned idiom 7).
type claimsClock struct{ now time.Time }

func (c *claimsClock) Now() time.Time { return c.now }

// claimsControl is a device channel no adjudication may reach (the tests
// stop at authorize — a refused or reaped-precondition transaction never
// touches the device).
type claimsControl struct{ t *testing.T }

func (c claimsControl) Status(context.Context) (device.Status, error) {
	c.t.Fatal("authorize must not call the device")
	return device.Status{}, nil
}

func (c claimsControl) Select(context.Context, string) (device.TransitionResult, error) {
	c.t.Fatal("authorize must not call the device")
	return device.TransitionResult{}, nil
}

// newClaimsSwitcher builds one entry's switcher around a fake clock and a
// captured evidence sink.
func newClaimsSwitcher(t *testing.T) (*Switcher, *claimsClock, *[]string) {
	t.Helper()
	clk := &claimsClock{now: time.Unix(1_730_000_000, 0)}
	var lines []string
	sw, err := NewSwitcher(SwitcherOptions{
		Entry:      "remote-device-a",
		Owner:      ActorIdentity("remote-device-a"),
		Registered: map[string]SwitchTarget{"model-o-chat": {Model: "/m.gguf", ContextTokens: 65536}},
		Control:    claimsControl{t: t},
		Latch:      NewSwitchLatch(0),
		Now:        clk.Now,
		Report:     func(string, string) {},
		Log:        func(s string) { lines = append(lines, s) },
	})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}
	return sw, clk, &lines
}

func claimsEvidence() SwitchEvidence {
	return SwitchEvidence{
		Owner:               ActorIdentity("remote-device-a"),
		UnresolvedOwnership: []string{"async-v1-stuck"},
	}
}

// POS/NEG: a fresh claim refuses switch_unresolved_ownership; the same claim
// aged past ClaimEvidenceTTL is REAPED (named evidence logged) and no longer
// refuses — while a younger companion claim still does.
func TestAuthorizeReapsStaleClaimsAndRefusesFresh(t *testing.T) {
	t.Parallel()
	sw, clk, lines := newClaimsSwitcher(t)

	// NEG (unchanged precondition): a fresh open claim is not switch
	// authority.
	if r := sw.authorize("model-o-chat", claimsEvidence()); r == nil ||
		r.Code != CodeSwitchUnresolvedOwnership {
		t.Fatalf("fresh claim: refusal = %+v, want %s", r, CodeSwitchUnresolvedOwnership)
	}

	// POS: aged past the bound, the claim is stale evidence — reaped and the
	// precondition passes (the latch gate is untripped, the target is
	// registered).
	clk.now = clk.now.Add(ClaimEvidenceTTL + time.Second)
	if r := sw.authorize("model-o-chat", claimsEvidence()); r != nil {
		t.Fatalf("stale claim must be reaped, got refusal %+v", r)
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "claims_reaped") || !strings.Contains(joined, "async-v1-stuck") {
		t.Fatalf("reap must log named evidence naming the job, got %q", joined)
	}

	// NEG: a younger companion claim alongside the stale one still refuses
	// (the reap is per name — never a blanket pass).
	ev := claimsEvidence()
	ev.UnresolvedOwnership = []string{"async-v1-stuck", "async-v1-young"}
	clk.now = clk.now.Add(time.Second) // async-v1-young seen first here
	ref := sw.authorize("model-o-chat", ev)
	if ref == nil || ref.Code != CodeSwitchUnresolvedOwnership {
		t.Fatalf("young companion claim: refusal = %+v, want %s", ref, CodeSwitchUnresolvedOwnership)
	}
	if !strings.Contains(ref.Msg, "async-v1-young") || strings.Contains(ref.Msg, "async-v1-stuck") {
		t.Fatalf("refusal must name exactly the fresh claims, got %q", ref.Msg)
	}
}

// Filter boundary semantics: first sight is fresh, the TTL boundary itself is
// NOT reaped (strictly greater), past it is; aging is MONOTONIC across
// absence (an intermittent re-offer of one queued job cannot stay young
// forever), and a name absent for a full TTL is evicted (bounded bookkeeping).
func TestClaimsReaperFilterBoundaries(t *testing.T) {
	t.Parallel()
	r := NewClaimsReaper(0)
	base := time.Unix(1_730_000_000, 0)

	// First sight: fresh; no reap.
	fresh, reaped := r.Filter(base, []string{"a", "b"})
	if len(fresh) != 2 || len(reaped) != 0 {
		t.Fatalf("first sight: fresh=%v reaped=%v, want both fresh", fresh, reaped)
	}

	// Exactly at the TTL: still fresh (the bound is strict).
	fresh, reaped = r.Filter(base.Add(ClaimEvidenceTTL), []string{"a"})
	if len(fresh) != 1 || len(reaped) != 0 {
		t.Fatalf("at TTL: fresh=%v reaped=%v, want fresh", fresh, reaped)
	}

	// Absent for less than a TTL: the age is preserved (monotonic aging).
	fresh, reaped = r.Filter(base.Add(ClaimEvidenceTTL+time.Second), []string{"a"})
	if len(fresh) != 0 || len(reaped) != 1 || reaped[0].Job != "a" {
		t.Fatalf("past TTL after absence: fresh=%v reaped=%v, want a reaped", fresh, reaped)
	}

	// The reaped name re-appearing is adjudicated against its ORIGINAL age
	// (re-observed churn never resets the window): still stale.
	fresh, reaped = r.Filter(base.Add(ClaimEvidenceTTL+2*time.Second), []string{"a"})
	if len(fresh) != 0 || len(reaped) != 1 {
		t.Fatalf("re-observed stale claim: fresh=%v reaped=%v, want reaped", fresh, reaped)
	}

	// A name absent for a full TTL is evicted; its later claim is a NEW claim
	// (fresh window) and the bookkeeping is bounded.
	r2 := NewClaimsReaper(10 * time.Second)
	r2.Filter(base, []string{"gone"})
	r2.Filter(base.Add(11*time.Second), []string{"other"})
	if _, known := r2.first["gone"]; known {
		t.Fatalf("a name absent past the TTL must be evicted, map = %v", r2.first)
	}
	fresh, _ = r2.Filter(base.Add(12*time.Second), []string{"gone"})
	if len(fresh) != 1 {
		t.Fatalf("a re-appearing name after eviction is a fresh claim, got %v", fresh)
	}
}

// A custom TTL is honored and a non-positive TTL selects the documented bound
// (a bound is always active — never unbounded evidence).
func TestClaimsReaperTTLSelection(t *testing.T) {
	t.Parallel()
	if got := NewClaimsReaper(0).ttl; got != ClaimEvidenceTTL {
		t.Errorf("TTL 0 = %s, want %s", got, ClaimEvidenceTTL)
	}
	if got := NewClaimsReaper(-time.Second).ttl; got != ClaimEvidenceTTL {
		t.Errorf("negative TTL = %s, want %s", got, ClaimEvidenceTTL)
	}
	if got := NewClaimsReaper(time.Minute).ttl; got != time.Minute {
		t.Errorf("explicit TTL = %s, want 1m", got)
	}
}
