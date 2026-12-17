package arbiter

// sweep.go — the PERIODIC reaper sweep (G1): the original's
// gpu_arbiter/arbiter.py `start_reaper_thread` + `reap()` (a 30s daemon sweep
// serving every card, "reap failures are swallowed so the reaper never dies").
// One concern per file: the steady-state twin of the startup orphan recovery —
// reap provably-dead/expired holders and check the deferred restore EVEN WITH
// ZERO INCOMING TRAFFIC. Before this sweep the port's reap/isDead logic ran
// only on the request path (decision.go), so stale lease rows sat expired for
// hours feeding the switch/cold-start refusals (2026-10-30: rows > 1h past
// expiry while 3,740 switch_not_idle + 3,296 cold_start_denied hot-looped).

import (
	"time"

	"github.com/nextark/mg3-core/core/wire"
)

// ReapInterval is the reaper cadence — the original's 30s
// (_REAPER_INTERVAL_SECS / arbiter.py:1274,1472-1499; the scheduling study's
// recommendation table row 11: KEEP 30s and port it).
const ReapInterval = 30 * time.Second

// ReapSweep runs one reaper cycle over every governed card and returns the
// deferred restores it minted so the caller can ship them (the original's
// check_deferred_restore half — one restore rides one result, and the sweep
// drains the free cards). It is Acquire-independent: it never waits for
// traffic. Per-card failures never escape the sweep ("reap failures are
// swallowed so the reaper never dies").
func (a *Arbiter) ReapSweep() []wire.RuntimeGrant {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()

	var grants []wire.RuntimeGrant
	for _, card := range a.readyCards() {
		_ = a.reapCard(card) // a failed card never stops the sweep
	}
	for {
		g := a.takePendingRestore()
		if g == nil {
			break
		}
		grants = append(grants, *g)
	}
	return grants
}

// reapCard runs one card's classify-and-reap pass with no requester — the
// exact request-path rule (decision.go's holder classification + reapDead)
// driven by the clock alone. It is one hold of its own: its host probes take
// their picture at its entry (A6), so a direct call (the reaper polls, the
// tests) never rides a stale picture from a finished hold, and the sweep's
// per-card polls re-probe exactly as the old code did.
func (a *Arbiter) reapCard(card string) error {
	a.beginHold()
	bounds, ok := a.reg.CardArbiterBounds(card)
	if !ok {
		return nil // an ungoverned card is not this sweep's to decide (INV-arbiter-7/10)
	}
	now := a.now()
	checker := a.checkerFor(card)
	ls := newLeaseState(card, now, checker)
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return err
	}
	for _, row := range rows {
		h := holderFromRow(row, card, a.liveness, a.hostram, now)
		// retained is the row-lifetime rule (types.go): a live lease for an
		// active row, the restore-debt anchor for a released one (present, but
		// holdsNow is the separate HOLDING rule).
		if h.retained(checker, now) {
			// G2 (2026-10-30): a live-process holder with no backed GPU work
			// past the abandoned-idle fence is ABANDONED (the original's _abandoned
			// idle countdown) — never a live competitor for the card. A
			// released row is the restore anchor and is exempt: idleness is
			// its normal state.
			if !h.released && a.abandonedIdleFor(h, now) {
				ls.markDead(h.id, h)
				continue
			}
			ls.add(h)
			continue
		}
		// INV-arbiter-8: unproven/expired identity is dead until reaped
		// (reapDead, once the card's VRAM is observable).
		ls.markDead(h.id, h)
	}
	a.reapDead(ls, checker, bounds)
	// A waiting claim that aged out is ended here too: its purge is the
	// reported end of its hold (the lapsed line, the hold-ended wake that
	// lifts the queue's entry hold). Left to the decision paths alone, a claim
	// that lapsed on a card with no traffic was noticed only when somebody
	// asked for that card again (the display poll purged it until ).
	a.purgeExpiredClaims(card, now, bounds.RefusalFresh)
	return nil
}
