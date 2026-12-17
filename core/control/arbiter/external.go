package arbiter

import (
	"time"

	"github.com/nextark/mg3-core/core/config"
)

// externalStarved reports whether an EXTERNAL requester's waiting claim on the
// card has waited its band's window (the queue's `band_wait_secs`,
// INV-queue-6) against the managed holder it meets. The age is the claim's
// ORIGINAL arrival (created_at — a refresh retargets wait_start, never
// created_at). No claim or an unreadable store reads false: a wait is never
// promoted on a guess.
func (a *Arbiter) externalStarved(req Request, bounds config.ArbiterBounds, now time.Time) bool {
	claims, err := a.store.waitClaimsView(req.Card, now, a.claimFresh(req.Card))
	if err != nil {
		return false
	}
	for _, c := range claims {
		if c.Withdrawn || c.OwnerID != req.Owner || c.CreatedAt.IsZero() {
			continue
		}
		return a.externalClaimStarved(c, now) // the window's one reader (group.go)
	}
	return false
}

// noteExternal logs one external requester's decision on a card when the
// OUTCOME changes (granted / yielded / the refusal kind, host_lock and fenced
// included): the holder it met, that holder's priority and how long the
// holder has been idle. Until 2026-11-02 the arbiter logged nothing about
// external claims and a render starving behind a warm park took an afternoon
// to see. With the claim's lapse (noteClaimLapsed) the journal gives every
// wait of an external requester as [first poll, last poll + claim life]
// without a line per poll: on 2026-11-10 those windows had to be rebuilt from
// the per-acquire `class_eval` dump (deleted 2026-11-12, CO-12). rule names
// the decision's RULE (docs/BATCH_RELEASE_PLAN.md item 6) — the warm-hold
// regime the answer was decided under; "-" when no release rule governs.
func (a *Arbiter) noteExternal(req Request, outcome, why, rule string, holder *holder, now time.Time) {
	key := req.Card + "|" + req.Owner
	if a.extOutcome == nil {
		a.extOutcome = map[string]string{}
	}
	// A change of outcome or of the refusing fact's kind is a line; the fit's
	// figures move with every poll and are carried, never compared
	// (whyKind, INV-arbiter-13). Item 6: a change of RULE (the regime) is a
	// line too — a mark cleared, a cool-off expired.
	sig := outcome + "|" + whyKind(why) + "|" + ruleKind(rule)
	if a.extOutcome[key] == sig {
		return
	}
	a.extOutcome[key] = sig
	holderRole, holderPrio, idle := "-", 0, -1.0
	if holder != nil {
		holderRole, holderPrio = holder.role, holder.priority
		if t, ok := a.idleSince[holder.id]; ok {
			idle = now.Sub(t).Seconds()
		}
	}
	if why == "" {
		// AA-6 (CORE_REQUESTS 2026-11-26): a grant that weighed host RAM logs
		// its fit numbers as a refusal does — an empty why BECOMES the fit line.
		if req.fitLine != "" {
			why = req.fitLine
		} else {
			why = "-"
		}
	} else if req.fitLine != "" {
		// A non-empty why (the holder's fact) carries the fit line after a
		// space.
		why += " " + req.fitLine
	}
	if rule == "" {
		rule = "-"
	}
	a.tracef("external_claim card=%s requester=%s priority=%d outcome=%s holder=%q holder_priority=%d holder_idle_secs=%.0f host_ram_bytes=%d why=%s rule=%s",
		req.Card, req.Owner, req.Priority, outcome, holderRole, holderPrio, idle, req.HostRAMBytes, why, rule)
}

// noteClaimLapsed logs a waiting claim the store purged for age
// (INV-arbiter-11): its requester stopped asking. The line carries the whole
// wait (the claim's first arrival, its last refresh, which is the last poll,
// and the moment it lapsed) and forgets the requester's last outcome, so its
// next poll, if any, opens a new wait with a line of its own.
func (a *Arbiter) noteClaimLapsed(card string, c waitClaim, fresh time.Duration) {
	delete(a.extOutcome, card+"|"+c.OwnerID)
	a.noteHoldEnded(card)
	a.tracef("wait_claim card=%s owner=%s job=%s unit=%q priority=%d event=lapsed withdrawn=%v stood_from=%s last_refresh=%s lapsed_at=%s inv=INV-arbiter-11",
		card, c.OwnerID, c.JobID, c.Unit, c.Priority, c.Withdrawn,
		stamp(c.CreatedAt), stamp(c.WaitStart), stamp(c.WaitStart.Add(fresh)))
}

// stamp renders a claim time for the journal in local time, like the
// journal's own stamps; the zero time is "-".
func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format(time.RFC3339)
}
