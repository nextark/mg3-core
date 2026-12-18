package lifecycle

// The incident identity's execution half (the queue-fixes design note): the arbiter
// stop-grant's GrantID is the interruption identity, recorded on the
// racing-completion run_failed. The single correctness boundary the design
// names: a terminal on a backend with NO in-flight stop must carry an EMPTY
// id — never a stale grant.
//
//   - a completion racing an IN-FLIGHT instructed stop (beginCompletionID
//     loses to stopInProgress) carries the stop grant's id;
//   - a completion racing NO stop (beginCompletionID wins) carries none;
//   - a completion on an ALREADY-stopped backend (b.stopped, no in-flight
//     stop) reads the EMPTY id — the grant recorded at the stop is cleared
//     with stopInProgress, so it is never stale.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/execution/slot"
	"github.com/nextark/mg3-core/core/wire"
)

// TestRacingCompletionCarriesTheStopGrantID: the lifecycle records the stop
// grant's id at the stop (actuateStop sets stopGrantID beside
// stopInProgress); a completion that races the in-flight stop reads it through
// beginCompletionID — the identity the queue's entry breaker dedups on.
func TestRacingCompletionCarriesTheStopGrantID(t *testing.T) {
	t.Parallel()
	var states []string
	m, card := unitManager(t, &fakeUnitControl{}, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	// A stop that blocks inside its unit stop: stopInProgress stands while the
	// completion races it.
	gate := gatedUnitStop{m.unitControl, make(chan struct{}), make(chan struct{})}
	m.unitControl = gate
	const grantID = "stop-grant-race-001"
	m.RecordGrant(wire.RuntimeGrant{Entry: card, Runtime: "model-chat", GrantID: grantID,
		JobID: "borrow", Decision: wire.RuntimeDecisionStop,
		ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the instructed stop never started")
	}
	// The completion races the IN-FLIGHT stop: it loses (beginCompletionID
	// false) and carries the stop grant's id — the interruption identity.
	ok, id := b.beginCompletionID()
	if ok {
		t.Fatal("a completion entered the backend under an in-flight instructed stop")
	}
	if id != grantID {
		t.Fatalf("racing-completion incident id = %q, want %q (the stop grant's ID)", id, grantID)
	}
	// The stop completes; the grant id is cleared with stopInProgress.
	close(gate.finish)
	waitForUnit(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !b.stopInProgress && b.stopped
	})
	m.mu.Lock()
	stale := b.stopGrantID
	m.mu.Unlock()
	if stale != "" {
		t.Fatalf("stopGrantID = %q after the stop ended, want empty (never a stale grant)", stale)
	}
	// A completion on the ALREADY-stopped backend (no in-flight stop) reads the
	// EMPTY id — the single correctness boundary.
	ok, id = b.beginCompletionID()
	if ok {
		t.Fatal("a completion entered the stopped backend")
	}
	if id != "" {
		t.Fatalf("stopped-backend incident id = %q, want empty (no in-flight stop: never a stale grant)", id)
	}
}

// TestCompletionRacingNoStopCarriesNoIncidentID: a completion that WINS
// against no stop (the healthy path) carries no incident id — the empty shape
// the queue counts per-attempt.
func TestCompletionRacingNoStopCarriesNoIncidentID(t *testing.T) {
	t.Parallel()
	var states []string
	m, card := unitManager(t, &fakeUnitControl{}, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	ok, id := b.beginCompletionID()
	if !ok {
		t.Fatal("a healthy backend refused a completion")
	}
	if id != "" {
		t.Fatalf("healthy-completion incident id = %q, want empty (no stop: no identity)", id)
	}
	b.Unreserve()
}

// TestCompleteCarriesTheStopGrantIDThroughTheClientSeam: the lifecycle's
// COMPLETE birth point (complete.go's refusal branch) is the execution
// owner's first carry of the identity — a completion that enters while an
// instructed stop is IN FLIGHT loses and its RunError carries the stop grant's
// ID (the identity the boundary later publishes as wire.Err.IncidentID).
// The refusal is typed and the error unwraps to it (RunErrorOf).
func TestCompleteCarriesTheStopGrantIDThroughTheClientSeam(t *testing.T) {
	t.Parallel()
	var states []string
	m, card := unitManager(t, &fakeUnitControl{}, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	// A stop that blocks inside its unit stop: stopInProgress stands while the
	// completion races it.
	gate := gatedUnitStop{m.unitControl, make(chan struct{}), make(chan struct{})}
	m.unitControl = gate
	const grantID = "stop-grant-complete-001"
	m.RecordGrant(wire.RuntimeGrant{Entry: card, Runtime: "model-chat", GrantID: grantID,
		JobID: "borrow", Decision: wire.RuntimeDecisionStop,
		ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the instructed stop never started")
	}
	// The completion races the IN-FLIGHT stop at the client seam: the refusal
	// carries the stop grant's ID as its interruption identity.
	res, err := b.Complete(context.Background(), "racing-job", nil, card)
	if err == nil {
		close(gate.finish)
		t.Fatal("a completion entered the backend under an in-flight instructed stop")
	}
	close(gate.finish)
	if res.Err != nil {
		t.Fatalf("the refusal rides the error branch too: res.Err = %v", res.Err)
	}
	var typed *slot.RunError
	if !errors.As(err, &typed) {
		t.Fatalf("the racing completion's error is not a typed RunError: %v", err)
	}
	if typed.IncidentID != grantID {
		t.Fatalf("racing-completion incident id = %q, want %q (the stop grant's ID)", typed.IncidentID, grantID)
	}
	// The correctness boundary holds through the public seam: once the stop
	// ends, a completion on the stopped backend reads the EMPTY id — never a
	// stale grant.
	waitForUnit(t, func() bool { return b.Stopped() })
	res, err = b.Complete(context.Background(), "after-stop", nil, card)
	if err == nil {
		t.Fatal("a completion entered the stopped backend")
	}
	typed = nil
	if !errors.As(err, &typed) {
		t.Fatalf("the stopped-backend error is not a typed RunError: %v", err)
	}
	if typed.IncidentID != "" {
		t.Fatalf("stopped-backend incident id = %q, want empty (the grant cleared with stopInProgress)", typed.IncidentID)
	}
}

// TestReserveIDMatchesBeginCompletionID: the EXPORTED identity seam the plane
// calls (cardclient.go's readiness gate) answers exactly what the lifecycle-
// private beginCompletionID answers — the same win/lose and the same id — on
// the healthy path, under an in-flight stop, and on an already-stopped backend.
func TestReserveIDMatchesBeginCompletionID(t *testing.T) {
	t.Parallel()
	var states []string
	m, card := unitManager(t, &fakeUnitControl{}, &states)
	b, err := m.Start(context.Background(), Decision{ModelKey: "model-chat", Card: card})
	if err != nil {
		t.Fatal(err)
	}
	// Healthy: the reservation WINS and carries no id.
	ok, id := b.ReserveID()
	if !ok || id != "" {
		b.Unreserve()
		t.Fatalf("healthy ReserveID = (%v, %q), want (true, \"\")", ok, id)
	}
	b.Unreserve()
	// In-flight stop: the reservation LOSES and carries the stop grant's id.
	gate := gatedUnitStop{m.unitControl, make(chan struct{}), make(chan struct{})}
	m.unitControl = gate
	const grantID = "stop-grant-reserve-001"
	m.RecordGrant(wire.RuntimeGrant{Entry: card, Runtime: "model-chat", GrantID: grantID,
		JobID: "borrow", Decision: wire.RuntimeDecisionStop,
		ExpiresAt: float64(time.Now().Add(time.Minute).Unix())})
	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the instructed stop never started")
	}
	ok, id = b.ReserveID()
	close(gate.finish)
	if ok || id != grantID {
		t.Fatalf("in-flight ReserveID = (%v, %q), want (false, %q)", ok, id, grantID)
	}
	// Already stopped: the reservation loses and reads the EMPTY id — never a
	// stale grant (the single correctness boundary).
	waitForUnit(t, func() bool { return b.Stopped() })
	ok, id = b.ReserveID()
	if ok || id != "" {
		t.Fatalf("stopped-backend ReserveID = (%v, %q), want (false, \"\")", ok, id)
	}
}
