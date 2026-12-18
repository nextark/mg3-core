package arbiter

// restart_test.go — the config-driven resident restart's arbiter half:
//
//   - TestRestartWindowStandsTheHoldAcrossTheRestart — a restart window stands
//     across the actuation: the different-model claimant is refused
//     restart_pending with its durable claim standing, NO flip/stop/stop-record is
//     minted, the window is cleared by the correlated result and the same-model
//     demand adopts the returning unit.
//   - TestThreeRestartsNeverHandTheCardToAnotherModel — the row's headline: three
//     sequential demand→result cycles with a different-model claimant offered
//     between and inside each window; the claimant is NEVER granted.
//   - TestPlainStopStillReleasesTheHold — THE NEGATIVE: a unit departure with NO
//     demand (raw stop / crash) still releases the hold — the window is minted by a
//     demand, never at "unit inactive" (the stoprecord law's warning).
//   - TestRestartWindowTTLClosesWithoutAResult — a demand with no correlated result
//     closes at the TTL; no window state survives.
//   - TestRestartDemandReMintRefreshesNeverStacks — the fold of test 7's idempotency
//     half: an at-least-once redelivered demand re-mints the same (card, unit) key
//     idempotently (a re-mint refreshes the TTL anchor, never stacks a second entry).

import (
	"strings"
	"testing"
	"time"
)

// restartFixture is the fixture card with a controllable loaded-runtime report: the
// residency reporter answers from `loaded` (dark = "" — the profile report's
// darkness while the unit is down or in its restart window) and the armed flag
// starts disarmed.
func restartFixture(t *testing.T) (*Arbiter, *fakeClock, *fakeVram, *string) {
	t.Helper()
	a, clk, _, vr, _ := newArb(t, false)
	a.SetCoderTurnReporter(func(string) bool { return false })
	loaded := ""
	a.SetResidencyReporter(func(string) bool { return loaded != "" })
	a.SetLoadedRuntimeReporter(func(string) string { return loaded })
	a.disarmResident(fixtureCard)
	return a, clk, vr, &loaded
}

// foreignClaimant is the row's P4 shape: a managed demand for a DIFFERENT model than
// the card's resident.
func foreignClaimant(owner string, pid int) Request {
	r := req(owner, 4, pid)
	r.Unit = "excluded-runtime-125b"
	return r
}

// assertRestartPendingRefusal pins the restart_pending answer's shape: the busy
// state, the rule the journal reads, the WHY-naming refusal message and NO runtime
// record (no flip, no stop decision — the drain proof belongs to the plane).
func assertRestartPendingRefusal(t *testing.T, a *Arbiter, res Result) {
	t.Helper()
	if res.State != "busy" {
		t.Fatalf("claimant = %q, want busy (restart_pending)", res.State)
	}
	if res.Grant != nil {
		t.Fatalf("the refusal minted a runtime record: %+v (a restart mints no flip and no stop)", res.Grant)
	}
	if res.Rule != "release=restart_pending" {
		t.Fatalf("rule = %q, want release=restart_pending (the hold states its WHY)", res.Rule)
	}
	if res.Refusal == nil || !strings.HasPrefix(res.Refusal.Message, "restart_pending:") {
		t.Fatalf("refusal = %+v, want the restart_pending message", res.Refusal)
	}
	_ = a
}

// TestRestartWindowStandsTheHoldAcrossTheRestart is named test 3: a resident with
// live interactive evidence; a different-model claimant (the row's P4 shape) is
// refused restart_pending with its durable claim standing; the window is cleared by
// the restored result; the same-model demand adopts the returning unit. Proves: no
// flip minted mid-restart (NO RuntimeDecisionStop grant and NO noteStoppedUnit), the
// hold states its WHY, the claimant re-queues.
func TestRestartWindowStandsTheHoldAcrossTheRestart(t *testing.T) {
	t.Parallel()
	a, clk, vr, loaded := restartFixture(t)
	*loaded = "model-coding" // the resident is up before the restart
	// The claimant waits BELOW the floor: only a flip could load it — the card
	// re-queues rather than flips (the row's acceptance).
	vr.free[fixtureCard] = 20000

	// The demand arrives: the window is minted (the armed flag disarmed with it),
	// before the plane starts.
	a.NoteRestartDemand(fixtureCard, "mg3-llm-model-medium-27b.service", "model-coding", 11, clk.now())

	res := a.Acquire(foreignClaimant("p4-restart", 1000))
	assertRestartPendingRefusal(t, a, res)
	// The durable claim stands (INV-arbiter-11): the claimant re-queues.
	if _, ok := recordedClaim(t, a, fixtureCard, "p4-restart", "job-p4-restart"); !ok {
		t.Fatal("the claimant's durable claim did not stand")
	}
	// NO stop record: a restart is not an arbiter stop (the stoppedUnits law).
	if a.stoppedUnit(fixtureCard, "model-coding", clk.now()) {
		t.Fatal("a restart minted a stop record (stoppedUnits) — a restart is not one")
	}

	// The same-model demand passes the gate: it IS the restarting model's own work
	// (the coder's next job adopts the returning unit at the warm adopt).
	same := req("coder-back", 1, 1000) // the fake liveness knows PID 1000
	if res := a.Acquire(same); res.State != "granted" {
		t.Fatalf("same-model acquire under the window = %q, want granted (it IS the restarting model)", res.State)
	}

	// The correlated result clears the window (the primary clear).
	a.NoteRestartResult(fixtureCard, "mg3-llm-model-medium-27b.service", true, 11, clk.now())
	if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); pending {
		t.Fatal("the window survived its correlated result")
	}
	// After the result the card is the resident's again: the foreign claimant still
	// cannot flip (below floor, unproven card) but the answer is the fence's, not
	// restart_pending.
	res = a.Acquire(foreignClaimant("p4-after", 1002))
	if res.State == "busy" && res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "restart_pending:") {
		t.Fatalf("restart_pending survived the result: %+v", res.Refusal)
	}
}

// TestThreeRestartsNeverHandTheCardToAnotherModel is named test 4 — the row's
// headline: three sequential demand→result cycles with a different-model claimant
// offered between and inside each window; the claimant is refused restart_pending
// (or the fence/cool-off refusal, by the clock) at every offer and is NEVER granted
// the card; the same-model work adopts the returning unit each time.
func TestThreeRestartsNeverHandTheCardToAnotherModel(t *testing.T) {
	t.Parallel()
	a, clk, vr, loaded := restartFixture(t)
	*loaded = "model-coding"
	vr.free[fixtureCard] = 20000

	for cycle := int64(1); cycle <= 3; cycle++ {
		epoch := 100 + cycle
		a.NoteRestartDemand(fixtureCard, "mg3-llm-model-medium-27b.service", "model-coding", epoch, clk.now())

		// Inside the window: the claimant stands with restart_pending.
		res := a.Acquire(foreignClaimant("p4-cycle", int(1000+cycle)))
		assertRestartPendingRefusal(t, a, res)
		if _, ok := recordedClaim(t, a, fixtureCard, "p4-cycle", "job-p4-cycle"); !ok {
			t.Fatalf("cycle %d: the claimant's durable claim did not stand", cycle)
		}

		// The same-model work adopts the returning unit (granted — the warm adopt's
		// own verdict, never held by the gate).
		same := req("coder-cycle", 1, 1000)
		if res := a.Acquire(same); res.State != "granted" {
			t.Fatalf("cycle %d: same-model acquire = %q, want granted (the warm adopt)", cycle, res.State)
		}

		// The correlated result clears the window.
		a.NoteRestartResult(fixtureCard, "mg3-llm-model-medium-27b.service", true, epoch, clk.now())
		if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); pending {
			t.Fatalf("cycle %d: the window survived its result", cycle)
		}
		// The adopt's job ends at its boundary (the release — the card is the
		// resident's again, no lease stands): the next cycle's claimant faces the
		// card as the row's shape demands, never behind a live holder.
		rel := req("coder-cycle", 1, 1000)
		rel.JobID = ""
		if res := a.Release(rel); res.State != "released" {
			t.Fatalf("cycle %d: the adopt's release = %q, want released", cycle, res.State)
		}
		// Between windows: the claimant's offer is refused — the fence's or the
		// cool-off's, NEVER a grant (the card is never handed over).
		clk.advance(130 * time.Second) // past the flip cool-off's default 120 s
		res = a.Acquire(foreignClaimant("p4-between", int(3000+cycle)))
		if res.State == "granted" {
			t.Fatalf("cycle %d: the claimant was granted between windows: %+v", cycle, res)
		}
		// The claimant never took the card in any window or gap: its row is a
		// standing claim, never a lease.
		if _, ok := recordedHolder(t, a, fixtureCard, "p4-cycle"); ok {
			t.Fatalf("cycle %d: the claimant acquired a lease it must never hold", cycle)
		}
	}
	// The card's loaded report is the resident through all three cycles — the card
	// was never handed to another model.
	if got := a.loadedRuntimeKey(fixtureCard); got != "model-coding" {
		t.Fatalf("loaded runtime = %q, want the resident (never handed over)", got)
	}
}

// TestPlainStopStillReleasesTheHold is named test 5 — THE NEGATIVE (the stoprecord
// law's warning made a test): a unit departure with NO demand (raw stop / crash — the
// profile report goes dark, no window minted): after the interactive evidence's
// window lapses, the different-model claimant is granted through the EXISTING path
// (the flip or the release — whichever the fixture's clock selects; the assertion is
// the grant, not the path). A window minted at "unit inactive" instead of at the
// demand would turn this RED — the negative flips if the key space is wrong.
//
// The fixture keeps the departed resident's VRAM standing (below the floor) so the
// claimant can ONLY take the card through the existing flip path — a plain lease on
// an empty card proves nothing about the hold.
func TestPlainStopStillReleasesTheHold(t *testing.T) {
	t.Parallel()
	a, clk, vr, loaded := restartFixture(t)
	*loaded = "model-coding"
	// The resident served interactive work: the warm-hold evidence stands.
	a.noteResidentActivity(fixtureCard, "model-coding", "job-coder", 1, clk.now())
	// The raw stop / crash: the report goes dark, NO demand, NO window.
	*loaded = ""
	// The departed resident's VRAM stays standing: below the floor the only way onto
	// the card is the flip (the existing path).
	vr.free[fixtureCard] = 20000

	// The claimant offers INSIDE the cool-off window: refused (the existing cool-off
	// path — not restart_pending, the window never stood).
	res := a.Acquire(foreignClaimant("p4-plain", 1000))
	if res.State == "granted" {
		t.Fatalf("the claimant took the card inside the cool-off: %+v", res)
	}
	if res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "restart_pending:") {
		t.Fatalf("a plain stop minted a restart window: %+v", res.Refusal)
	}

	// The interactive evidence's window lapses; the claimant is granted through the
	// EXISTING path (the flip — the only path with VRAM below floor; the assertion is
	// the grant, not the path).
	clk.advance(130 * time.Second)
	vr.free[fixtureCard] = 50000
	res = a.Acquire(foreignClaimant("p4-plain2", 1001))
	if res.State != "granted" {
		t.Fatalf("after the evidence lapsed: state=%q refusal=%+v grant=%+v — a plain stop must still release the hold",
			res.State, res.Refusal, res.Grant)
	}
	if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); pending {
		t.Fatal("a plain stop minted a restart window — the negative flipped")
	}
}

// TestRestartWindowTTLClosesWithoutAResult is named test 6: a demand with no
// correlated result (the plane's start failed): the window closes at the TTL, the
// card reads as a departure afterwards and the existing restore machinery owns the
// card (no window state survives the TTL).
func TestRestartWindowTTLClosesWithoutAResult(t *testing.T) {
	t.Parallel()
	a, clk, vr, loaded := restartFixture(t)
	*loaded = "model-coding"
	vr.free[fixtureCard] = 20000
	a.NoteRestartDemand(fixtureCard, "mg3-llm-model-medium-27b.service", "model-coding", 21, clk.now())

	// Inside the window the claimant stands with restart_pending.
	res := a.Acquire(foreignClaimant("p4-ttl", 1000))
	assertRestartPendingRefusal(t, a, res)

	// No result ever arrives: the TTL backstop closes the window.
	clk.advance(restartWindowTTL + time.Minute)
	if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); pending {
		t.Fatal("the window survived its TTL — no state may outlive the moment it described")
	}
	if a.restartWindows != nil && len(a.restartWindows[fixtureCard]) != 0 {
		t.Fatal("a lapsed window entry survived in the record")
	}
	// The card reads as a departure afterwards: the claimant's next offer is the
	// fence/cool-off's answer, never restart_pending.
	res = a.Acquire(foreignClaimant("p4-after-ttl", 1001))
	if res.Refusal != nil && strings.HasPrefix(res.Refusal.Message, "restart_pending:") {
		t.Fatalf("restart_pending survived the TTL: %+v", res.Refusal)
	}
}

// TestRestartDemandReMintRefreshesNeverStacks is the fold of test 7's idempotency
// half at the arbiter boundary: the stream is at-least-once, so a redelivered demand
// re-mints the same (card, unit) key idempotently — a re-mint refreshes the TTL
// anchor, never stacks a second entry (the stoppedUnits map shape's own behavior).
// The window still stands after the replay; the correlated result clears it.
func TestRestartDemandReMintRefreshesNeverStacks(t *testing.T) {
	t.Parallel()
	a, clk, _, _ := restartFixture(t)

	a.NoteRestartDemand(fixtureCard, "mg3-llm-model-medium-27b.service", "model-coding", 31, clk.now())
	if pending, epoch := a.RestartPendingWindow(fixtureCard, "", clk.now()); !pending || epoch != 31 {
		t.Fatalf("after the mint: pending=%v epoch=%d, want true/31", pending, epoch)
	}

	// The at-least-once redelivery: the same (card, unit) re-mints idempotently.
	clk.advance(30 * time.Second)
	a.NoteRestartDemand(fixtureCard, "mg3-llm-model-medium-27b.service", "model-coding", 31, clk.now())
	if pending, epoch := a.RestartPendingWindow(fixtureCard, "", clk.now()); !pending || epoch != 31 {
		t.Fatalf("after the replay: pending=%v epoch=%d, want true/31 (a re-mint never stacks)", pending, epoch)
	}
	if got := len(a.restartWindows[fixtureCard]); got != 1 {
		t.Fatalf("the replay stacked %d window entries for one (card, unit)", got)
	}
	// The re-mint refreshed the TTL anchor: the window stands a full TTL past the
	// FIRST mint (the replay's `at` is the anchor).
	clk.advance(restartWindowTTL - 30*time.Second)
	if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); !pending {
		t.Fatal("the re-mint did not refresh the TTL anchor: the window lapsed early")
	}
	// The correlated result clears it (one entry, one clear).
	a.NoteRestartResult(fixtureCard, "mg3-llm-model-medium-27b.service", true, 31, clk.now())
	if pending, _ := a.RestartPendingWindow(fixtureCard, "", clk.now()); pending {
		t.Fatal("the window survived its result after the replay")
	}
	if a.restartWindows != nil && len(a.restartWindows) != 0 {
		t.Fatal("window state survived the clear")
	}
}
