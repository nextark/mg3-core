package arbiter

// Retry-hint scaling (INV-arbiter-11): the wire carries retry_after_secs as
// WHOLE SECONDS (shared/spec/lease.json RefusedResponse; the gateway's
// wrapLeaseResult normalizes the Duration with int(res.RetryAfter.Seconds())).
// A hint built from a raw *Secs int into the nanosecond time.Duration field
// round-trips to the wire as 0 — a false "retry now" hint. Every named window
// is therefore scaled at its use site (x * time.Second — the host-lock fix in
// 34d5916 is the pattern), and these tests read exactly what a caller reads:
// each named bucket's hint round-trips its sane non-zero second value, and a
// zero remains only where it is the honest one (see the zero cases below).

import (
	"testing"
	"time"
)

// wireRetrySecs mirrors the gateway's wire normalization (wrapLeaseResult) so
// every assertion is the value a caller actually sees on the wire.
func wireRetrySecs(res Result) int { return int(res.RetryAfter.Seconds()) }

// assertHint pins one refusal's retry hint: the exact whole-second window (no
// sub-second dust), and the same non-zero value after the wire normalization.
func assertHint(t *testing.T, res Result, wantSecs int) {
	t.Helper()
	want := time.Duration(wantSecs) * time.Second
	if res.RetryAfter != want {
		t.Fatalf("retry hint = %v, want exactly %v (whole seconds)", res.RetryAfter, want)
	}
	if res.RetryAfter%time.Second != 0 {
		t.Fatalf("retry hint %v carries sub-second dust (the wire truncates to whole seconds)", res.RetryAfter)
	}
	if got := wireRetrySecs(res); got != wantSecs {
		t.Fatalf("wire retry_after_secs = %d, want %d (a raw-int hint truncates to 0 — a false \"retry now\")", got, wantSecs)
	}
}

// TestRetryHintNoCardIsANonZeroWholeSecond is the POS for every unknown-card
// fence (Acquire, Renew and Release each carried the raw-int hint): the
// terminal "fix the registry" window round-trips its named second value.
func TestRetryHintNoCardIsANonZeroWholeSecond(t *testing.T) {
	a, _, _, _, _ := newArb(t, false)
	unknown := reqOn("GPU-unknown", "x", 1, 1000)
	for _, tc := range []struct {
		name string
		res  Result
	}{
		{"Acquire", a.Acquire(unknown)},
		{"Renew", a.Renew(unknown)},
		{"Release", a.Release(unknown)},
		{"RecordDemand", a.RecordDemand(unknown)},
	} {
		if tc.res.State != refusalKindNoCard {
			t.Fatalf("%s on an unknown card = %q, want %q", tc.name, tc.res.State, refusalKindNoCard)
		}
		assertHint(t, tc.res, retryUnknownCardSecs)
	}
}

// TestRetryHintFencedIsANonZeroWholeSecond is the POS for the drain-unproven
// fence (INV-arbiter-8): the named "wait for the reaper or manual recovery"
// window round-trips its second value.
func TestRetryHintFencedIsANonZeroWholeSecond(t *testing.T) {
	a, _, liv, _, _ := newArb(t, false)
	if res := a.Acquire(req("hb", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	a.vram = nil // the drain cannot be proven (INV-arbiter-6/8)
	liv.markGone(1000)
	res := a.Acquire(req("new", 1, 1002))
	if res.State != refusalKindFenced {
		t.Fatalf("dead holder with unproven drain = %q, want %q", res.State, refusalKindFenced)
	}
	assertHint(t, res, retryFencedSecs)
}

// TestRetryHintInsufficientVRAMIsANonZeroWholeSecond is the POS for the VRAM
// fence (INV-arbiter-6 — unreadable is unproven, never free): the flip-control
// window round-trips its second value.
func TestRetryHintInsufficientVRAMIsANonZeroWholeSecond(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)
	vr.unreadable = true
	res := a.Acquire(req("h", 2, 1000))
	if res.State != refusalKindInsufficientVRAM {
		t.Fatalf("unproven VRAM fence = %q, want %q", res.State, refusalKindInsufficientVRAM)
	}
	assertHint(t, res, retryFlipSecs)
}

// TestRetryHintHolderUnprovenIsANonZeroWholeSecond is the POS for the unproven
// flip (INV-arbiter-4). A real flip-over-yield is not reachable through the
// public Acquire surface (arbiter5a_test.go's note: a reconstructed holder
// always opens a cooperative-yield window first), so the flip path is driven
// directly here the way arbiter4_test.go drives flipBacked: grant() over a
// live winner with an open yield window and an unbacked request.
func TestRetryHintHolderUnprovenIsANonZeroWholeSecond(t *testing.T) {
	a, clk, _, _, _ := newArb(t, false)
	bounds, ok := a.reg.CardArbiterBounds(fixtureCard)
	if !ok {
		t.Fatal("the fixture card must carry arbiter bounds")
	}
	winner := &holder{
		id: "h", role: "model-coding", priority: 2, card: fixtureCard,
		phase: LeasePhaseActive, start: clk.now(), expiry: clk.now().Add(900 * time.Second),
		claimedPID: 1000, claimedStartTicks: 999, livePID: 1000, liveStartTicks: 999,
		yielded: true, yieldUntil: clk.now().Add(60 * time.Second), // open yield window
	}
	ls := newLeaseState(fixtureCard, clk.now(), a.checkerFor(fixtureCard))
	ls.add(winner)
	unbacked := Request{Card: fixtureCard, Owner: "w", Priority: 1, TTLSeconds: 300}
	res := a.grant(ls, unbacked, bounds, winner)
	if res.State != refusalKindHolderUnproven {
		t.Fatalf("unbacked flip = %q, want %q", res.State, refusalKindHolderUnproven)
	}
	assertHint(t, res, retryFlipSecs)
}

// TestRetryHintHostLockIsANonZeroWholeSecond anchors the pattern the other
// buckets now follow (34d5916's fix): the host-lock refusal's named window
// round-trips its non-zero second value.
func TestRetryHintHostLockIsANonZeroWholeSecond(t *testing.T) {
	a, _, _, _, hs := newArb(t, false)
	hs.excluded("excluded-runtime-125b")
	if res := a.Acquire(reqUnit(fixtureCard, "excl", "excluded-runtime-125b", 3, 1000)); res.State != "granted" {
		t.Fatalf("excluded grant must arm the host lock, got %q", res.State)
	}
	res := a.Acquire(reqUnit(thirdCard, "plain", "model-coding-4", 1, 1001))
	if res.State != refusalKindHostLock {
		t.Fatalf("non-excluded admission under a held host lock = %q, want %q", res.State, refusalKindHostLock)
	}
	assertHint(t, res, retryHostLockSecs)
}

// TestRetryHintHonestZero pairs the POS above with the zero that IS honest:
// a refusal that leaves a waiting claim reports when asking again is useful
// (the card's managed idle-flip threshold, never zero and never the claim's
// whole life), on a card with a freshness window and on one without; the
// spec's own documented non-retryable zero stays (RefusedResponse.
// retry_after_secs: "0 for non-retryable refusals such as owner_unproven" —
// renew of a never-holder).
func TestRetryHintHonestZero(t *testing.T) {
	a, _, _, vr, _ := newArb(t, false)

	// POS: the hint of a named-bucket refusal (refuse()).
	if res := a.Acquire(req("h", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant must succeed, got %q", res.State)
	}
	res := a.Acquire(req("w", 3, 1001))
	if res.State != refusalKindPriorityLow {
		t.Fatalf("equal-or-better incumbent = %q, want %q", res.State, refusalKindPriorityLow)
	}
	assertHint(t, res, int(a.cardManagedIdleFlip(fixtureCard)/time.Second))

	// thirdCard configures no refusal_fresh_secs: the same hint, not a zero.
	vr.free[thirdCard] = 50000
	if res := a.Acquire(reqOn(thirdCard, "h3", 2, 1000)); res.State != "granted" {
		t.Fatalf("initial grant on thirdCard must succeed, got %q", res.State)
	}
	res = a.Acquire(reqOn(thirdCard, "w3", 3, 1001))
	if res.State != refusalKindPriorityLow {
		t.Fatalf("equal-or-better incumbent on thirdCard = %q, want %q", res.State, refusalKindPriorityLow)
	}
	assertHint(t, res, int(a.cardManagedIdleFlip(thirdCard)/time.Second))

	// NEG (the spec's documented zero): owner_unproven is the non-retryable
	// refusal the spec pins at 0 ("do not retry with the same PID").
	res = a.Renew(req("ghost", 2, 1002))
	if res.State != refusalKindOwnerUnproven {
		t.Fatalf("renew of a never-holder = %q, want %q", res.State, refusalKindOwnerUnproven)
	}
	if res.RetryAfter != 0 {
		t.Fatalf("owner_unproven is non-retryable: hint must be the honest 0, got %v", res.RetryAfter)
	}
}

// TestAClientThatObeysTheHintKeepsItsClaim: `retry_after_secs` means "do not
// ask before". A requester that asks again exactly when the hint says must
// find its claim still standing, with its original arrival: until 2026-11-11
// the hint was the claim's whole life, so the claim had just been purged every
// time (the journal of 2026-11-10/11: after a `queue_busy` the next ask never
// came before 300.4 s, and the wait age started over each cycle).
func TestAClientThatObeysTheHintKeepsItsClaim(t *testing.T) {
	t.Parallel()
	a, clk, _, _, _ := newArb(t, false)
	holder := req("h", 1, 1000)
	if res := a.Acquire(holder); res.State != "granted" {
		t.Fatalf("the holder's acquire = %q", res.State)
	}
	waiter := borrower("gpu-persona-a-0123456789ab", 2, 1001)
	standing := func() (waitClaim, bool) {
		claims, err := a.store.waitClaimsView(fixtureCard, clk.now(), a.claimFresh(fixtureCard))
		if err != nil {
			t.Fatalf("read claims: %v", err)
		}
		for _, c := range claims {
			if c.OwnerID == waiter.Owner && !c.Withdrawn {
				return c, true
			}
		}
		return waitClaim{}, false
	}
	res := a.Acquire(waiter)
	if res.State != refusalKindQueueBusy || res.RetryAfter <= 0 {
		t.Fatalf("the waiter behind a running job = %q hint=%v, want %q with a hint", res.State, res.RetryAfter, refusalKindQueueBusy)
	}
	first, ok := standing()
	if !ok {
		t.Fatalf("the refusal left no claim")
	}
	// Obey the hint for well over one claim life.
	for waited := time.Duration(0); waited < 3*a.claimFresh(fixtureCard); waited += res.RetryAfter {
		clk.advance(res.RetryAfter)
		a.Renew(holder) // the running job heartbeats
		c, ok := standing()
		if !ok {
			t.Fatalf("%v into the wait the claim was gone when the requester came back on the hint (%v)", waited+res.RetryAfter, res.RetryAfter)
		}
		if !c.CreatedAt.Equal(first.CreatedAt) {
			t.Fatalf("the claim's arrival moved from %v to %v: its wait age started over", first.CreatedAt, c.CreatedAt)
		}
		if res = a.Acquire(waiter); res.State != refusalKindQueueBusy || res.RetryAfter <= 0 {
			t.Fatalf("the waiter's next ask = %q hint=%v", res.State, res.RetryAfter)
		}
	}
}
