package gateway

// The Device-A lifecycle verbs' correlated-result sink (review 2026-12-11 blocker 1). The execution plane's named
// entry's actor performs a lifecycle verb (runtime.stop / runtime.start) on its
// serial fence and reports the CORRELATED result — the device drain proof on
// success, or the named refusal (switch_not_idle / transition_failed) — as
// wire.LifecycleResult across the one control<->execution channel. This sink
// keeps the LAST result per entry (the snapshot-replaces-previous idiom of
// slot.state / profile.state — the stream's at-least-once delivery stays
// idempotent) and wakes the stop/start route's waiter, so the caller reads
// stopped/started or switch_not_idle instead of only a submission receipt
// (the review: "Today's HTTP `stopping` receipt only acknowledges submission
// and the router discards the device's result body").
//
// The frame carries NO terminal authority beyond the lifecycle receipt: it
// never moves a queue row, never terminalizes a job, never holds a card. It is
// the transition's proof (or refusal), nothing more.

import (
	"github.com/nextark/mg3-core/core/wire"
)

// noteLifecycleResult routes one lifecycle.result frame into the sink: the
// result replaces the entry's last one, and any waiter the stop/start route
// parked on that entry is woken with it (the correlated answer of the demand
// the route sent). A result for an entry with no waiter is still recorded (the
// snapshot read serves a later route).
func (s *StreamListener) noteLifecycleResult(res wire.LifecycleResult) {
	s.lifecycleMu.Lock()
	s.lifecycle[res.Entry] = res
	ch, ok := s.lifecycleWait[res.Entry]
	delete(s.lifecycleWait, res.Entry)
	s.lifecycleMu.Unlock()
	if ok && ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// LifecycleResult is the stop/start route's read of the entry's LAST correlated
// lifecycle result (the snapshot): the device drain proof (OK) or the named
// refusal (Reason). ok reports whether a result has been recorded for the entry
// since the route began waiting.
func (s *StreamListener) LifecycleResult(entry string) (wire.LifecycleResult, bool) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	res, ok := s.lifecycle[entry]
	return res, ok
}

// awaitLifecycleResult parks the stop/start route's waiter on the entry and
// blocks (bounded) for the correlated result of the demand the route just sent.
// It returns the result and true when one arrives inside the bound, or the zero
// result and false on the bound (a silent plane reads pending, never a fake
// result). A result that already landed before the park is returned at once.
func (s *StreamListener) awaitLifecycleResult(entry string, bound <-chan struct{}) (wire.LifecycleResult, bool) {
	// A result already recorded (the transition answered before the route
	// parked) is returned at once.
	s.lifecycleMu.Lock()
	if res, ok := s.lifecycle[entry]; ok {
		s.lifecycleMu.Unlock()
		return res, true
	}
	ch := make(chan wire.LifecycleResult, 1)
	s.lifecycleWait[entry] = ch
	s.lifecycleMu.Unlock()

	select {
	case res := <-ch:
		return res, true
	case <-bound:
		s.lifecycleMu.Lock()
		delete(s.lifecycleWait, entry)
		s.lifecycleMu.Unlock()
		return wire.LifecycleResult{}, false
	}
}

// entryHasOutstandingOffer is the stop route's drain/idle guard's outstanding-
// offer read (review 2026-12-11 blocker 1): the entry's listener busy-
// marks include QUEUED outstanding offers (markEntryBusy lands pre-send at
// offer()), so an offer in flight between the HTTP idle observation and the
// stop's consumption makes the entry NOT idle even when no running queue row
// names it yet. This is the listener's own mark truth (EntryLoad), never a
// second derivation — the guard never stops an entry it cannot prove idle.
func (s *StreamListener) entryHasOutstandingOffer(entry string) bool {
	return s.EntryLoad(entry) > 0
}

// EntryOccupied implements LifecycleResults: the entry holds any work — an
// accepted generation OR a queued outstanding offer (the listener's mark truth,
// EntryLoad — the marks include the pre-send outstanding offer). The drain/idle
// guard fences a stop against an offer in flight this way (review 2026-12-11
// blocker 1): the guard never stops an entry it cannot prove idle.
func (s *StreamListener) EntryOccupied(entry string) bool {
	return s.entryHasOutstandingOffer(entry)
}

// AwaitResult implements LifecycleResults: park for the entry's correlated
// lifecycle result (the device transition's proof or refusal) of the demand the
// route just sent, bounded. ok reports whether a result arrived inside the bound.
func (s *StreamListener) AwaitResult(entry string, bound <-chan struct{}) (lifecycleOutcome, bool) {
	res, ok := s.awaitLifecycleResult(entry, bound)
	if !ok {
		return lifecycleOutcome{}, false
	}
	return lifecycleOutcome{OK: res.OK, Reason: res.Reason}, true
}

// The config-driven resident restart's correlated-result sink. The execution
// plane's Manager.Restart reports the drain proof `restored` or the named refusal as
// wire.RestartResult across the one control<->execution channel. This sink keeps the
// LAST result per (entry, unit) (the snapshot-replaces-previous idiom of lifecycle)
// and wakes the restart route's waiter, so the caller reads restored or the refusal
// instead of only a submission receipt.
//
// The frame carries NO terminal authority beyond the restart receipt: it never moves
// a queue row, never terminalizes a job, never holds a card. It is the transition's
// proof (or refusal), nothing more.

// SetRestartSink wires the arbiter's restart-window clear at the correlated result
// (the gateway's Server wires the arbiter's NoteRestartResult).
func (s *StreamListener) SetRestartSink(fn func(wire.RestartResult)) {
	s.restartSinkMu.Lock()
	s.restartSink = fn
	s.restartSinkMu.Unlock()
}

// restartKey is the (entry, unit) identity a restart result is keyed on.
func restartKey(entry, unit string) string { return entry + "\x00" + unit }

// noteRestartResult routes one restart.result frame into the sink: the result
// replaces the (entry, unit)'s last one, any waiter the route parked on it is woken
// with it, and the arbiter's bounded restart window is cleared through restartSink
// (the correlated result is the PRIMARY clear — the unit is back). A result for a
// (entry, unit) with no waiter is still recorded (the snapshot read serves a later
// route) and still clears the window.
func (s *StreamListener) noteRestartResult(res wire.RestartResult) {
	key := restartKey(res.Entry, res.Unit)
	s.restartMu.Lock()
	s.restart[key] = res
	ch, ok := s.restartWait[key]
	delete(s.restartWait, key)
	s.restartMu.Unlock()
	if ok && ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
	// The arbiter's bounded restart window clears at the correlated result.
	s.restartSinkMu.Lock()
	sink := s.restartSink
	s.restartSinkMu.Unlock()
	if sink != nil {
		sink(res)
	}
}

// AwaitRestartResult parks the route's waiter on the (entry, unit) and blocks
// (bounded) for the correlated result of the demand the route just sent. It returns
// the result and true when one arrives inside the bound, or the zero result and false
// on the bound (a silent plane reads pending, never a fake result). A result that
// already landed before the park is returned at once.
func (s *StreamListener) AwaitRestartResult(entry, unit string, bound <-chan struct{}) (wire.RestartResult, bool) {
	key := restartKey(entry, unit)
	// A result already recorded (the verb answered before the route parked) is
	// returned at once.
	s.restartMu.Lock()
	if res, ok := s.restart[key]; ok {
		s.restartMu.Unlock()
		return res, true
	}
	ch := make(chan wire.RestartResult, 1)
	s.restartWait[key] = ch
	s.restartMu.Unlock()

	select {
	case res := <-ch:
		return res, true
	case <-bound:
		s.restartMu.Lock()
		delete(s.restartWait, key)
		s.restartMu.Unlock()
		return wire.RestartResult{}, false
	}
}
