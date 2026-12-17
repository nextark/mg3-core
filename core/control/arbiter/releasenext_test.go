package arbiter

// A release that names the releaser's next job (releasenext.go): the claim is
// exactly the one a refused acquire for that job would have recorded.

import (
	"testing"
	"time"
)

func nextClaimOn(t *testing.T, a *Arbiter, owner string) (waitClaim, bool) {
	t.Helper()
	claims, err := a.store.waitClaimsView(fixtureCard, a.now(), a.claimFresh(fixtureCard))
	if err != nil {
		t.Fatalf("read claims: %v", err)
	}
	for _, c := range claims {
		if c.OwnerID == owner && !c.Withdrawn {
			return c, true
		}
	}
	return waitClaim{}, false
}

func TestReleaseWithNextRecordsTheClaimARefusedAcquireWould(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	ext := holding(t, a, externalRender1, 2)
	next := borrower(externalRender2, 2, 1001)
	next.JobID = "render-2"
	// The next job already asked once and was refused: its claim has an arrival.
	if res := a.Acquire(next); res.State == "granted" {
		t.Fatalf("the next job took a held card")
	}
	first, ok := nextClaimOn(t, a, externalRender2)
	if !ok {
		t.Fatalf("the refused acquire left no claim")
	}

	clk.advance(60 * time.Second)
	a.Renew(ext)
	res, code := a.ReleaseWithNext(ext, NextClaim{Owner: externalRender2, Priority: 2, JobID: "render-2"})
	if res.State != "released" || code != "" {
		t.Fatalf("release with next = %q code=%q, want released and recorded", res.State, code)
	}
	got, ok := nextClaimOn(t, a, externalRender2)
	if !ok {
		t.Fatalf("no claim stands after the release")
	}
	if got.Unit != "" || got.Priority != 2 || got.JobID != "render-2" {
		t.Fatalf("the claim = %+v, want a unit-less P2 claim for render-2", got)
	}
	if !got.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("the claim's arrival moved from %v to %v: the wait already served was lost", first.CreatedAt, got.CreatedAt)
	}
	if !got.WaitStart.Equal(clk.now()) {
		t.Fatalf("the claim's freshness was not renewed at the release: wait_start=%v now=%v", got.WaitStart, clk.now())
	}
	// It lapses like any claim: the freshness window after this assertion.
	clk.advance(a.claimFresh(fixtureCard))
	if _, ok := nextClaimOn(t, a, externalRender2); ok {
		t.Fatalf("the claim outlived the freshness window")
	}
}

func TestReleaseWithNextNamesWhyNothingWasRecorded(t *testing.T) {
	t.Parallel()

	t.Run("a withdrawn claim is not resurrected", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		ext := holding(t, a, externalRender1, 2)
		next := borrower(externalRender2, 2, 1001)
		next.JobID = "render-2"
		a.Acquire(next)
		if rel := a.Release(next); rel.State != "released" { // the client cancelled that job
			t.Fatalf("the cancel = %q", rel.State)
		}
		res, code := a.ReleaseWithNext(ext, NextClaim{Owner: externalRender2, Priority: 2, JobID: "render-2"})
		if res.State != "released" || code != NextClaimWithdrawn {
			t.Fatalf("release naming a withdrawn job = %q code=%q, want released and %q", res.State, code, NextClaimWithdrawn)
		}
		if _, ok := nextClaimOn(t, a, externalRender2); ok {
			t.Fatalf("a withdrawn claim came back")
		}
	})

	t.Run("a release of nothing still records the next job", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		gone := borrower(externalRender1, 2, 1001) // its lease was already ended
		res, code := a.ReleaseWithNext(gone, NextClaim{Owner: externalRender2, Priority: 2, JobID: "render-2"})
		if res.State != refusalKindNotReady || code != "" {
			t.Fatalf("release of nothing with a next = %q code=%q, want %q and recorded", res.State, code, refusalKindNotReady)
		}
		if _, ok := nextClaimOn(t, a, externalRender2); !ok {
			t.Fatalf("the next job's claim does not stand")
		}
	})

	t.Run("no governed card, nothing recorded", func(t *testing.T) {
		t.Parallel()
		a, _, _, _, _ := newArb(t, false)
		stray := Request{Owner: externalRender1, Priority: 2} // no card, no row
		if _, code := a.ReleaseWithNext(stray, NextClaim{Owner: externalRender2, Priority: 2}); code != NextCardUnknown {
			t.Fatalf("release with no card = %q, want %q", code, NextCardUnknown)
		}
	})
}
