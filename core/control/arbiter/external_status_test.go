package arbiter

// SE-11: the arbiter's status read names every external (unit-less) claim on
// a card — the holder of a lease and the requester standing in a waiting
// claim that holds none — with its priority and the arbiter's own since-anchor
// (a renewal or a refresh never moves it). Managed (unit-naming) rows, a
// withdrawn claim and a claim past its freshness window are not external
// claims.

import (
	"testing"
	"time"
)

func TestExternalClaimsNameHoldersAndWaiters(t *testing.T) {
	t.Parallel()
	a, clk, _, vr, _ := newArb(t, false)
	vr.free[thirdCard] = 50000 // fence headroom on the registry's other card

	// An external holder on the other card.
	ext := reqOn(thirdCard, "gpu-ext-holder", 2, 1002)
	ext.Unit = ""
	if got := a.Acquire(ext); got.State != "granted" {
		t.Fatalf("external grant = %q, want granted", got.State)
	}
	heldAt := clk.now()
	clk.advance(10 * time.Second)

	// An active managed turn on the first card; an external requester waits
	// behind it (a refusal records its waiting claim) and so does a managed one.
	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed grant = %q", got.State)
	}
	waiter := req("gpu-ext-waiter", 3, 1001)
	waiter.Unit = ""
	if got := a.Acquire(waiter); got.State == "granted" || got.State == "yielded" {
		t.Fatalf("an external took an active managed turn's card: %q", got.State)
	}
	waitedAt := clk.now()
	if got := a.Acquire(req("coder2", 4, 1000)); got.State == "granted" {
		t.Fatalf("a second managed requester was granted an occupied card")
	}

	// Renewal and refresh never move the anchors.
	clk.advance(30 * time.Second)
	if got := a.Renew(ext); got.State != "renewed" {
		t.Fatalf("external renew = %q", got.State)
	}
	if got := a.Renew(req("coder", 1, 1000)); got.State != "renewed" {
		t.Fatalf("managed renew = %q", got.State)
	}
	_ = a.Acquire(waiter)

	claims, err := a.ExternalClaims()
	if err != nil {
		t.Fatalf("ExternalClaims: %v", err)
	}
	if len(claims) != 2 {
		t.Fatalf("external claims = %+v, want the holder and the waiter only", claims)
	}
	h, w := claims[0], claims[1]
	if h.State != ExternalHolding || h.Holder != "gpu-ext-holder" || h.Card != thirdCard ||
		h.Priority != 2 || !h.Since.Equal(heldAt) {
		t.Errorf("holder = %+v, want holding gpu-ext-holder on %s at P2 since %v", h, thirdCard, heldAt)
	}
	if w.State != ExternalWaiting || w.Holder != "gpu-ext-waiter" || w.Card != fixtureCard ||
		w.Priority != 3 || !w.Since.Equal(waitedAt) {
		t.Errorf("waiter = %+v, want waiting gpu-ext-waiter on %s at P3 since %v", w, fixtureCard, waitedAt)
	}

	// A withdrawn claim is terminal: the waiter's release withdraws it.
	if got := a.Release(waiter); got.State != "released" {
		t.Fatalf("waiter release = %q, want released (claim withdrawn)", got.State)
	}
	claims, err = a.ExternalClaims()
	if err != nil {
		t.Fatalf("ExternalClaims after withdraw: %v", err)
	}
	if len(claims) != 1 || claims[0].State != ExternalHolding {
		t.Fatalf("after withdraw = %+v, want the holder only", claims)
	}
}

func TestExternalClaimsSkipAWaitPastItsFreshness(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	if got := a.Acquire(req("coder", 1, 1000)); got.State != "granted" {
		t.Fatalf("managed grant = %q", got.State)
	}
	waiter := req("gpu-ext-waiter", 3, 1001)
	waiter.Unit = ""
	_ = a.Acquire(waiter)
	clk.advance(a.claimFresh(fixtureCard) + time.Second)
	claims, err := a.ExternalClaims()
	if err != nil {
		t.Fatalf("ExternalClaims: %v", err)
	}
	if len(claims) != 0 {
		t.Fatalf("a claim past its freshness window read as standing: %+v", claims)
	}
}
