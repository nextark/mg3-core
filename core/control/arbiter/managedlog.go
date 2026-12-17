package arbiter

import "strings"

// noteManaged logs a MANAGED requester's acquire that did not take the card:
// one `managed_claim` line per change of (job, outcome, why) on that card, and
// one line when that wait ends in a grant (CO-66). On 2026-11-12 a an excluded runtime job
// was refused 307 times and nothing said why: "host lock" was inferred. The
// journal names changes, never state (CO-12), so a run of identical refusals is
// one line; a grant that ends no logged wait logs nothing. why is the fact that
// refused it where the decision names one (the host lock's), else "-". rule
// names the decision's RULE (docs/BATCH_RELEASE_PLAN.md item 6:
// release=batch_done | batch_gap | interactive_hold | cooloff) — the warm-hold
// regime the answer was decided under; "-" when no release rule governs (a
// free card, a VRAM fence, the host lock).
//
// The requester is the (owner, job) pair, as a waiting claim is (claimID): a
// card's slot asks for each of its queued jobs under one owner lease. Until
// 2026-11-13 the entry was per owner, so a slot alternating six jobs logged
// every ask (13:20-13:40, 787 lines for 7 waits), and a job that never waited
// logged the grant ending another job's wait.
func (a *Arbiter) noteManaged(req Request, outcome, why, rule string, h *holder) {
	key := req.Card + "|" + req.Owner + "|" + req.JobID
	last, waiting := a.managedOutcome[key]
	if outcome == "granted" {
		if !waiting {
			// AA-6 (CORE_REQUESTS 2026-11-26): a grant that weighed host RAM
			// logs its fit numbers as a refusal does even when it ends no
			// logged wait (CO-12's one exception: the grant line IS the fit
			// line; an unweighed grant keeps CO-12's silence).
			if req.fitLine == "" {
				return
			}
		}
		delete(a.managedOutcome, key)
	} else {
		// Item 6: the rule kind joins the change signal — a change of regime
		// (a mark cleared, a cool-off expired) is a new line, like a change of
		// outcome or of the refusing fact.
		sig := outcome + "|" + whyKind(why) + "|" + ruleKind(rule)
		if waiting && last == sig {
			return
		}
		if a.managedOutcome == nil {
			a.managedOutcome = map[string]string{}
		}
		a.forgetEndedWaits(req.Card, key)
		a.managedOutcome[key] = sig
	}
	if why == "" {
		// AA-6 (CORE_REQUESTS 2026-11-26): a grant that weighed host RAM logs
		// its fit numbers as a refusal does — an empty why BECOMES the fit
		// line. The no-wait grant is CO-12's one exception: its grant line is
		// the fit line itself (the refusal it ends, if any, already named its
		// own fact).
		if req.fitLine != "" {
			why = req.fitLine
		} else {
			why = "-"
		}
	} else if req.fitLine != "" {
		// A non-empty why (the sparedBy/held_by fact) carries the fit line
		// after a space.
		why += " " + req.fitLine
	}
	if rule == "" {
		rule = "-"
	}
	holderID, holderPrio := "-", 0
	if h != nil {
		holderID, holderPrio = h.id, h.priority
	}
	a.tracef("managed_claim card=%s owner=%s job=%s unit=%s priority=%d outcome=%s why=%s rule=%s holder=%s holder_priority=%d inv=INV-arbiter-11",
		req.Card, req.Owner, req.JobID, req.Unit, req.Priority, outcome, why, rule, holderID, holderPrio)
}

// ruleKind is the change-signal part of a rule token (its first space-word:
// release=batch_done, release=cooloff, ...): the regime's identity, never its
// moving figures (CO-12: a line per change, never per poll).
func ruleKind(rule string) string {
	if rule == "" {
		return "-"
	}
	kind, _, _ := strings.Cut(rule, " ")
	return kind
}

// whyKind is the part of a refusal's why that names the fact: up to the first
// space. A host_ram_fit why carries the figures it was weighed with
// ("host_ram_fit need=… reserved=… available=…", INV-arbiter-13), which move
// with every poll; the journal names a change of the fact, never of the figures.
// A quoted why is a refusal's fixed message (decision.go): the whole of it is
// the fact.
func whyKind(why string) string {
	if strings.HasPrefix(why, `"`) {
		return why
	}
	kind, _, _ := strings.Cut(why, " ")
	return kind
}

// forgetEndedWaits drops the card's entries whose wait ended without a grant:
// the job's waiting claim is gone (withdrawn, or lapsed because it stopped
// asking), so its next ask is a new wait and logs again, as an external
// requester's does after its claim lapses. It runs only when a line is
// written, so the store is read per change, never per ask. An unreadable store
// keeps every entry: the next change reads it again.
func (a *Arbiter) forgetEndedWaits(card, keep string) {
	claims, err := a.store.waitClaimsView(card, a.now(), a.claimFresh(card))
	if err != nil {
		return
	}
	live := make(map[string]bool, len(claims))
	for _, c := range claims {
		if !c.Withdrawn {
			live[card+"|"+c.OwnerID+"|"+c.JobID] = true
		}
	}
	for key := range a.managedOutcome {
		if key != keep && strings.HasPrefix(key, card+"|") && !live[key] {
			delete(a.managedOutcome, key)
		}
	}
}
