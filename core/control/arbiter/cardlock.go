package arbiter

// cardlock.go — the operator card lock: one card's
// standing pin of a named model. The arbiter ENFORCES the lock (grant(),
// flipWarrants, the restore paths); the CLI (the lock CLI) is the actuator that
// loads the locked unit through the unit control (INV L5).
//
// One lock per card; multiple cards may be locked at once (L2). The lock is
// in-memory (L3: it ends at a control restart, like the standing drain) and
// is an enforcement state, not a lease (L4: no PID, no TTL, no job; it never
// competes in requestLease, never appears in OpenLeases, never ages). It is
// set and cleared only by the operator route (gateway /v1/card/lock).
//
// Enforcement is independent of the residency profile (the lock reads this
// state, never the plane's loadedRuntime/residency report), so it is correct
// even while the profile is stale. The lock creates NO new restore debt: it
// only gates pre-existing debt (a suppressed restore stays pending and fires
// after the unlock).

import (
	"sort"
	"strings"
	"time"
)

// cardLock is one card's standing pin (L4: no PID, no TTL, no job).
type cardLock struct {
	// unit is the registered model key the card is pinned to.
	unit string
	// since is when the lock was set (refreshed by a same-unit re-lock).
	since time.Time
	// reason is the operator's <ENGINE>-LOCK word, e.g. "MODEL-Q-LOCK".
	reason string
}

// CardLockView is the wire-shaped read of one card's lock, consumed by the
// gateway route and the queue overview. It is a value type: the zero value
// (Card empty) means no lock stands.
type CardLockView struct {
	// Card is the exact governed card id the lock stands on (INV-arbiter-10:
	// no aliasing).
	Card string `json:"card"`
	// Unit is the registered model key the card is pinned to.
	Unit string `json:"unit"`
	// Reason is the operator's lock word (display only, INV-config-5).
	Reason string `json:"reason"`
	// SinceUnix is when the lock was set, seconds since the epoch.
	SinceUnix float64 `json:"since_unix"`
}

// SetCardLock pins card to unit (L2: one lock per card; it replaces any
// standing lock — a same-unit re-lock just refreshes since/reason). Under
// a.mu. Returns the lock that now stands.
func (a *Arbiter) SetCardLock(card, unit, reason string) CardLockView {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.cardLocks == nil {
		a.cardLocks = map[string]*cardLock{}
	}
	lock := &cardLock{unit: unit, since: a.now(), reason: reason}
	a.cardLocks[card] = lock
	return lock.view(card)
}

// ClearCardLock releases card's lock. Under a.mu. ok is false when no lock
// stood (the drain's `released` semantics: the unlock CLI on an unlocked card is
// an idempotent no-op).
func (a *Arbiter) ClearCardLock(card string) (CardLockView, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	lock, ok := a.cardLocks[card]
	if !ok {
		return CardLockView{}, false
	}
	delete(a.cardLocks, card)
	return lock.view(card), true
}

// CardLockView reads card's lock (the zero value when none stands). Read-
// only, under a.mu.
func (a *Arbiter) CardLockView(card string) CardLockView {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.cardLockedView(card)
}

// cardLockedView is the unexported read, under the caller's held lock.
func (a *Arbiter) cardLockedView(card string) CardLockView {
	if lock, ok := a.cardLocks[card]; ok {
		return lock.view(card)
	}
	return CardLockView{}
}

// cardLocked is the decision-path predicate (unexported, under a.mu): the
// card's standing lock, if one stands.
func (a *Arbiter) cardLocked(card string) (*cardLock, bool) {
	lock, ok := a.cardLocks[card]
	return lock, ok
}

// view renders one lock as its wire-shaped read.
func (l *cardLock) view(card string) CardLockView {
	return CardLockView{
		Card:      card,
		Unit:      l.unit,
		Reason:    l.reason,
		SinceUnix: float64(l.since.Unix()),
	}
}

// AllCardLocks reads every standing lock (card order), under a.mu. The
// gateway route and the queue overview consume it; an empty slice means no
// lock stands anywhere.
func (a *Arbiter) AllCardLocks() []CardLockView {
	a.mu.Lock()
	defer a.mu.Unlock()

	cards := make([]string, 0, len(a.cardLocks))
	for card := range a.cardLocks {
		cards = append(cards, card)
	}
	sort.Strings(cards)
	out := make([]CardLockView, 0, len(cards))
	for _, card := range cards {
		out = append(out, a.cardLockedView(card))
	}
	return out
}

// CardLockSummary joins every standing lock's reason with "; " for the queue
// overview's reserved queue_lock field (the card-lock design note point 1). An
// empty string means no lock stands anywhere (the overview reports null).
func (a *Arbiter) CardLockSummary() string {
	return cardLockSummary(a.AllCardLocks())
}

// cardLockRestoreBlocked reports whether a standing lock on card suppresses
// a restore of the card's configured resident (the restore-suppression rule,
// the card-lock design note point 5): a lock whose pinned unit is NOT the
// card's resident would be flipped out by a resident restore, so the restore
// is suppressed while the lock stands. A restore whose target IS the locked
// unit passes through (the lock pins it, it does not remove it), and the
// lock's own actuation creates no new restore debt — it only gates
// pre-existing debt.
func (a *Arbiter) cardLockRestoreBlocked(card string) bool {
	lock, ok := a.cardLocked(card)
	if !ok {
		return false
	}
	c, ok := a.reg.Card(card)
	if !ok {
		return false
	}
	return lock.unit != c.ResidentModelKey()
}

// lockRefusal is the why= of a card_locked refusal: the lock's own words in
// the arbiter's voice, so the journal's why= line and the queue's
// entry-hold hold_detail both carry the lock's substance (the refusal's
// standing claim rides the existing lease_held cause — zero spec change).
func lockRefusal(lock *cardLock) string {
	if lock.reason != "" {
		return sprintf("card locked: %s pinned (%s)", lock.unit, lock.reason)
	}
	return sprintf("card locked: %s pinned", lock.unit)
}

// lockedUnitFor reports the unit a locked card's request must name to pass
// the grant gate (the card-lock design note point 6). ok is false when no lock
// stands. req.Unit is read DIRECTLY — never laneUnit, which maps every
// non-excluded unit to the card's resident and cannot distinguish two
// swappable peers.
//
//   - req.Unit == lock.unit            -> passes (L1: the lock never
//     deadlocks its own model's work);
//   - req.Unit != "" && != lock.unit   -> refuses card_locked;
//   - req.Unit == "" (unit-less)       -> passes only when the card's loaded
//     runtime IS the locked unit (the yield law is preserved — a unit-less
//     borrower never loads or switches on the locked card), else refuses.
func (a *Arbiter) cardLockAllows(card string, req Request) (allow bool, ok bool) {
	lock, locked := a.cardLocked(card)
	if !locked {
		return false, false
	}
	if req.Unit == "" {
		return a.loadedRuntimeKey(card) == lock.unit, true
	}
	return req.Unit == lock.unit, true
}

// cardLockSummary joins every standing lock's reason with "; " for the queue
// overview's reserved queue_lock field (the card-lock design note point 1). An
// empty string means no lock stands anywhere.
func cardLockSummary(locks []CardLockView) string {
	parts := make([]string, 0, len(locks))
	for _, l := range locks {
		if l.Reason != "" {
			parts = append(parts, l.Reason)
		}
	}
	return strings.Join(parts, "; ")
}
