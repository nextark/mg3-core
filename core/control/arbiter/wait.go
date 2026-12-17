package arbiter

// WaitReport is what a refused EXTERNAL requester can know about its wait
// (2026-11-02, persona_a's "where am I in the queue, what is ahead, when"): its
// rank among the card's waiting claims, the holder it waits behind and that
// holder's phase, and the two instants the arbiter's own rules would act on
// its behalf — the idle flip (same-or-higher priority against a parked holder)
// and its band's wait window (any priority). Every number is the arbiter's own
// fact; unknowns are nil, never a guessed zero. GET /api/gpu/lease projects
// it as the refusal's `wait` object (shared/spec/lease.json RefusedResponse).
type WaitReport struct {
	// Found is false when the requester has no waiting claim on the card
	// (a non-retryable refusal records none): nothing else is set.
	Found bool
	// Position is the claim's 1-based rank: priority ascending, then the
	// claim's original arrival. Ahead is Position-1.
	Position, Ahead int
	// WaitedSecs is the age of the claim's original arrival (created_at — a
	// refresh never moves it).
	WaitedSecs float64
	// Holder is the live holder the claim waits behind: a managed holder
	// (role = its runtime, with phase and idle age) or an external one
	// (role "external", always active — another render). Nil when the card
	// is free (the refusal was transient: a drain, a cooloff).
	Holder *WaitHolder
	// FlipInSecs is when a PARKED holder yields to this claim by priority
	// (same-or-higher): the idle-flip threshold minus the park's age, floored
	// at zero. Nil while the holder is active or the claim is weaker.
	FlipInSecs *float64
	// StarvationInSecs is when the claim's band window runs out and makes it
	// strong enough to flip an idle park whatever its priority (W(priority)
	// minus WaitedSecs, floored at zero; docs/QUEUE_PLAN.md A.3).
	StarvationInSecs *float64
}

// WaitHolder is the holder a waiting claim sees.
type WaitHolder struct {
	Role     string
	Priority int
	// Phase is "active" (backing a job) or "parked" (its job ended; held
	// for the warm idle hold). IdleSecs is the park's age, 0 while active.
	Phase    string
	IdleSecs float64
}

// WaitReportFor reads the requester's wait facts on card. Read-only: it
// records nothing and purges nothing.
func (a *Arbiter) WaitReportFor(card, owner string, priority int) WaitReport {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	now := a.now()
	if _, ok := a.reg.CardArbiterBounds(card); !ok {
		return WaitReport{}
	}
	claims, err := a.store.waitClaimsView(card, now, a.claimFresh(card))
	if err != nil {
		return WaitReport{}
	}
	rep := WaitReport{}
	rank, band := 0, 0
	for _, c := range claims {
		if c.Withdrawn {
			continue
		}
		rank++
		if c.OwnerID == owner {
			rep.Found = true
			rep.Position, rep.Ahead = rank, rank-1
			band = c.Priority
			if !c.CreatedAt.IsZero() {
				rep.WaitedSecs = now.Sub(c.CreatedAt).Seconds()
			}
			break
		}
	}
	if !rep.Found {
		return rep
	}
	rem := max(float64(a.reg.BandWaitSecs(band))-rep.WaitedSecs, 0)
	rep.StarvationInSecs = &rem
	rows, err := a.store.holdersOnCard(card)
	if err != nil {
		return rep
	}
	checker := a.checkerFor(card)
	for _, row := range rows {
		h := holderFromRow(row, card, a.liveness, a.hostram, now)
		if !h.retained(checker, now) {
			continue // released / dead: not what the claim waits behind
		}
		if h.role == "" {
			// An EXTERNAL holder (another render): it holds the card while
			// its GPU work runs; it has no park and no flip — the claim
			// waits for its release (or the abandoned-idle reap).
			rep.Holder = &WaitHolder{Role: "external", Priority: h.priority, Phase: "active"}
			break
		}
		wh := &WaitHolder{Role: h.role, Priority: h.priority, Phase: "active"}
		if t, ok := a.idleSince[h.id]; ok {
			wh.Phase = "parked"
			wh.IdleSecs = now.Sub(t).Seconds()
			if priority <= h.priority {
				rem := a.cardManagedIdleFlip(card).Seconds() - wh.IdleSecs
				if rem < 0 {
					rem = 0
				}
				rep.FlipInSecs = &rem
			}
		}
		rep.Holder = wh
		break
	}
	return rep
}
