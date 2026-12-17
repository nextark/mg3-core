package arbiter

import "time"

// flipTracker enforces INV-arbiter-5: a card flip requires live backing and
// flip hysteresis, with anchor inheritance. When a holder Yields, the winner
// of the flip inherits the yielding holder's flip anchor (anchor inheritance),
// so the hold clock does not reset every cycle — the hold applies from the
// oldest live anchor in the chain.
type flipTracker struct {
	// anchor is the oldest live holder's identity that anchors the current flip
	// (anchor inheritance: a chain of yields shares one anchor).
	anchorID string
	// anchorTS is when that anchor was established.
	anchorTS time.Time
	// holdSecs is the flip hold hysteresis: a flip is refused until
	// anchorTS+holdSecs (INV-arbiter-5).
	holdSecs int
	// pendingFlip is the claim id (owner, job) of the job whose flip is in
	// flight: its stop shipped and its next grant over a clean card is the
	// flip's grant (it carries stopped_units so the release restores the
	// resident).
	pendingFlip string
	// The queue offer that shipped a stop gets its retry window to complete the handoff.
	stopRetryUntil time.Time
}

// newFlipTracker starts a flip anchor on the first live holder.
func newFlipTracker(anchorID string, anchorTS time.Time, holdSecs int) *flipTracker {
	return &flipTracker{
		anchorID: anchorID,
		anchorTS: anchorTS,
		holdSecs: holdSecs,
	}
}

// holder returns the current anchor identity and its timestamp, if any.
func (f *flipTracker) anchor() (string, time.Time, bool) {
	if f.anchorID == "" {
		return "", time.Time{}, false
	}
	return f.anchorID, f.anchorTS, true
}

// flipUntil is the time until which a flip is refused (anchor + hold). It is
// zero when there is no active anchor.
func (f *flipTracker) flipUntil(now time.Time) time.Time {
	if f.anchorID == "" {
		return time.Time{}
	}
	if f.holdSecs <= 0 {
		return now // no hysteresis: hold is transparent
	}
	return f.anchorTS.Add(time.Duration(f.holdSecs) * time.Second)
}

// noteYield updates the anchor when a holder Yields: the winner inherits the
// anchor (anchor inheritance), so the hold clock continues from the oldest
// live anchor, not from the new holder's start (INV-arbiter-5). If the winner
// is a brand-new holder with no prior anchor, it becomes the new anchor.
func (f *flipTracker) noteYield(yielder, winner string, winnerStart time.Time) {
	// The anchor persists across a yield — anchor inheritance. Only adopt a
	// new anchor if the old anchor is no longer live (handled by the caller
	// reaping it) and the winner is genuinely new.
	if f.anchorID == "" {
		f.anchorID = winner
		f.anchorTS = winnerStart
	}
	// Otherwise keep the existing anchor: the hold continues from the oldest
	// live anchor in the chain.
}

// reset clears the anchor (called when the card has no live holder).
func (f *flipTracker) reset() {
	f.anchorID = ""
	f.anchorTS = time.Time{}
}
