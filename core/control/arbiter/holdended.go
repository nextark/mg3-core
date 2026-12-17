package arbiter

import "sync/atomic"

// The end of a hold on a card, told to the composition (CO-9).
//
// A requester the arbiter answers `busy` (a live holder, or a stronger claim
// standing) gets the same answer until a hold on that card ends: a lease is
// released or reaped, or a waiting claim is withdrawn or lapses. The queue
// holds its offers to such a card until then instead of re-asking on a clock,
// so it needs exactly those moments. Nothing else is reported: a renewal or a
// claim refresh changes no answer, and a grant only puts a new holder on the
// card (its end is reported in turn).
//
// The hook runs inside the decision that ended the hold, sometimes under the
// arbiter's lock: it must not block and must not call back into the arbiter.

// holdEnded is the composition's listener (nil = none). Atomic because two
// writers of claims (SignalQueueDemand, WithdrawQueueDemand) run outside the
// arbiter's lock.
type holdEndedHook = atomic.Pointer[func(card string)]

// SetHoldEnded binds the listener told each time a hold on a card ends.
func (a *Arbiter) SetHoldEnded(fn func(card string)) {
	if fn == nil {
		a.holdEnded.Store(nil)
		return
	}
	a.holdEnded.Store(&fn)
}

// noteHoldEnded tells the listener that a hold on card ended.
func (a *Arbiter) noteHoldEnded(card string) {
	if fn := a.holdEnded.Load(); fn != nil && card != "" {
		(*fn)(card)
	}
}
