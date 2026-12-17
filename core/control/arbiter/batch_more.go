package arbiter

import "time"

// batchMoreState is one live more-gap hold on a card (docs/BATCH_RELEASE_PLAN.md
// R3): the model a `more: true` batch job just ended on, when its gap window
// ends, and the band the job ran at. While the hold is live the card keeps that
// model loaded against a WEAKER waiter (its next call, while the model is still
// warm, never pays a model load); a stronger or equal waiter ships at once —
// `more` is a hint, never a rank (R3).
type batchMoreState struct {
	model string // the lane model key the job ran on (laneUnit of the row's role)
	end   time.Time
	band  int
}

// noteBatchMore arms or re-arms the card's more-gap hold for the model a
// `more: true` batch job just ended on: the card keeps the model loaded until
// now + the card's batch_gap_secs, against a strictly weaker waiter. model is
// the lane model key the job ran on (laneUnit of the released row's role — the
// same key the flip cool-off's hot-model evidence uses); band is the job's
// priority.
func (a *Arbiter) noteBatchMore(card, model string, band int, now time.Time) {
	if model == "" {
		return
	}
	if a.batchMore == nil {
		a.batchMore = map[string]map[string]batchMoreState{}
	}
	if a.batchMore[card] == nil {
		a.batchMore[card] = map[string]batchMoreState{}
	}
	a.batchMore[card][model] = batchMoreState{model: model, end: now.Add(a.cardBatchGap(card)), band: band}
}

// clearBatchMore drops the card's more-gap hold for one model (a non-more or
// interactive job for that model ended: R2 applies at the boundary — the card
// goes to the best waiter at once, no warm hold for a model whose next call is
// not expected).
func (a *Arbiter) clearBatchMore(card, model string) {
	if a.batchMore != nil {
		delete(a.batchMore[card], model)
	}
}

// noteBatchLeaver marks card's holder as a batch leaver (docs/BATCH_RELEASE_PLAN.md
// item 3, R2): its last job was batch and its model had no queued work when it
// left (a park renewal or a release). While the mark stands, a STRONG claim
// (same-or-higher priority, or past its band window) takes the card at once —
// the idle-flip threshold (decision.go), the release-side flip-hold defer
// (release.go), the restore grace (restore.go) and the grant-side flip hold
// (grant.go) do not delay the handoff. Cleared by the card's next grant or a
// new job start: the warm-hold question belongs to the new holder again.
func (a *Arbiter) noteBatchLeaver(card string, holderID string) {
	if a.batchLeaver == nil {
		a.batchLeaver = map[string]string{}
	}
	a.batchLeaver[card] = holderID
}

// clearBatchLeaver drops card's batch-leaver mark (a new job started, or a new
// holder took the card).
func (a *Arbiter) clearBatchLeaver(card string) {
	if a.batchLeaver != nil {
		delete(a.batchLeaver, card)
	}
}

// batchLeaverFree reports whether h is a BATCH leaver whose model has no queued
// work (docs/BATCH_RELEASE_PLAN.md item 3, R2): the holder's last job was
// batch (not a coder turn — managedGrace false, which includes an unattributed
// park) and no non-withdrawn waiting claim on the card names the holder's lane
// model (the model's own queued work). For such a holder the warm-hold timers
// that assume the model's next request is coming — the managed idle-flip
// threshold, the release-side flip-hold defer — do not delay the card's
// handoff to the best waiter: the batch's end is known, so the card goes at
// once. An interactive (coder) holder, or a batch holder whose model still has
// queued work, keeps the timers (work conservation). A nil or unit-less (external)
// holder is not a batch leaver here: the idle-flip rule's own external path owns
// it.
func (a *Arbiter) batchLeaverFree(card string, h *holder, now time.Time) bool {
	if h == nil || h.role == "" {
		return false
	}
	if a.managedGrace(h.jobID) {
		return false // an interactive (coder) turn: the warm hold is his
	}
	lane := a.laneUnit(card, h.role)
	if lane == "" {
		return false
	}
	// The model's own queued work: a non-withdrawn waiting claim on the card
	// whose unit runs on the holder's lane model. With one, the warm hold
	// stands (the model's next job is queued).
	claims, err := a.store.waitClaims(card, now, a.claimFresh(card))
	if err != nil {
		return false // unreadable demand fails open (the timers stay)
	}
	for _, c := range claims {
		if c.Withdrawn || c.Unit == "" {
			continue
		}
		if a.laneUnit(card, c.Unit) == lane {
			return false
		}
	}
	return true
}

// releaseRule names the rule (docs/BATCH_RELEASE_PLAN.md item 6) that stands
// for a handoff on card at its last holder's release: release=batch_done (the
// batch-leaver mark is live: its last job was batch, its model has no queued
// work — no warm hold, the card goes to the best waiter at once) or
// release=interactive_hold (no leaver mark: the interactive regime's default —
// an interactive turn's warm holds stand, or no batch end is recorded, so the
// model's next request is expected). It is the record for the cases where the
// holder's row is already gone (the flip's pre-clear reaped a released leaver
// row) but its release's mark still stands, and the default for a flip-stop
// with no mark. A caller that armed the more-gap holds its own rule
// (release=batch_gap) and says so itself.
func (a *Arbiter) releaseRule(card string) string {
	if a.batchLeaver[card] != "" {
		return "release=batch_done"
	}
	return "release=interactive_hold"
}

// holderHandoffRule names the rule (docs/BATCH_RELEASE_PLAN.md item 6) that
// will govern a LIVE holder's handoff at its job end — the fact a
// queue_busy refusal tells its caller (the card goes to the best waiter at
// the holder's boundary, under that rule): release=interactive_hold (an
// interactive turn: its warm holds stand), or for a BATCH holder —
// release=batch_gap (its latest hint said more: the release arms the
// more-gap hold), release=batch_done (its model has no queued work: no warm
// hold), else release=interactive_hold (its model still has queued work:
// the warm hold stands, the closest token). A nil or external (unit-less)
// holder names no rule (the external path's own facts own it).
func (a *Arbiter) holderHandoffRule(card string, h *holder, now time.Time) string {
	if h == nil || h.role == "" {
		return ""
	}
	if a.managedGrace(h.jobID) {
		return "release=interactive_hold"
	}
	if a.batchLeaverFree(card, h, now) {
		if lane := a.laneUnit(card, h.role); lane != "" && a.batchMoreReq[card] != nil && a.batchMoreReq[card][lane] {
			return "release=batch_gap"
		}
		return "release=batch_done"
	}
	return "release=interactive_hold"
}

// batchMoreHold reports the card's more-gap hold against a waiter of the given
// priority at now (docs/BATCH_RELEASE_PLAN.md R3): the longest remaining window
// of a live `more: true` hold whose band is strictly stronger than the
// waiter's. A stronger or equal waiter ships at once — `more` is a hint, never
// a rank. Zero when no live hold stands.
func (a *Arbiter) batchMoreHold(card string, priority int, now time.Time) time.Duration {
	if a.batchMore == nil {
		return 0
	}
	var rem time.Duration
	for _, s := range a.batchMore[card] {
		if s.end.After(now) && higherPriority(s.band, priority) {
			if d := s.end.Sub(now); d > rem {
				rem = d
			}
		}
	}
	return rem
}
