package arbiter

import (
	"sort"
	"time"
)

// higherPriority reports whether a is strictly more urgent than b. Lower
// priority numbers mean more urgent (P1 beats P2); equal is not higher
// (INV-arbiter-2: only a strictly more urgent waiter displaces).
func higherPriority(a, b int) bool { return a < b }

// decision is the outcome of a lease request on a card.
type decision int

const (
	decisionAccepted decision = iota
	decisionYielded
	decisionRefused
)

// leaseState is the arbiter's live view of every owner on one card (INV-arbiter-2,
// INV-arbiter-3: the full waiter set drives equal-priority and yield decisions).
// It separates live holders from dead-but-unreaped ones so the decision path can
// tell them apart (INV-arbiter-1 liveness, INV-arbiter-8 dead reaping).
type leaseState struct {
	card    string
	now     time.Time
	checker *livenessChecker

	// live maps owner id -> live, active holder.
	live map[string]*holder
	// dead maps owner id -> holder whose recorded identity is unproven this
	// cycle (dead under INV-arbiter-8, reaped once the card's VRAM is observable).
	dead map[string]*holder
}

// newLeaseState builds an empty state for a card at the cycle anchor.
func newLeaseState(card string, now time.Time, checker *livenessChecker) *leaseState {
	return &leaseState{
		card:    card,
		now:     now,
		checker: checker,
		live:    make(map[string]*holder),
		dead:    make(map[string]*holder),
	}
}

// add inserts or replaces a live holder by id.
func (s *leaseState) add(h *holder) { s.live[h.id] = h }

// markDead moves a holder out of the live set into the dead set: it stays as a
// row until the reap decides it (INV-arbiter-8). The caller reaps it.
func (s *leaseState) markDead(id string, h *holder) {
	delete(s.live, id)
	s.dead[id] = h
}

// get returns a holder by id from either set.
func (s *leaseState) get(id string) (*holder, bool) {
	if h, ok := s.live[id]; ok {
		return h, true
	}
	return s.dead[id], s.dead[id] != nil
}

// holderFor returns the live holder for an owner id, or nil when none.
func (s *leaseState) holderFor(id string) *holder {
	if h, ok := s.live[id]; ok {
		return h
	}
	return nil
}

// liveActive returns all live active holders on the card.
func (s *leaseState) liveActive() []*holder {
	out := make([]*holder, 0, len(s.live))
	for _, h := range s.live {
		out = append(out, h)
	}
	return out
}

// winner returns the single most-urgent live active holder per INV-arbiter-2:
// strictly lowest priority number first (P1 < P2), then earliest start.
// ("", false) when none.
func (s *leaseState) winner() (string, bool) {
	best := ""
	var bestPrio int
	var bestStart time.Time
	for _, h := range s.liveActive() {
		if best == "" || h.priority < bestPrio ||
			(h.priority == bestPrio && h.start.Before(bestStart)) {
			best = h.id
			bestPrio = h.priority
			bestStart = h.start
		}
	}
	return best, best != ""
}

// hasLive reports whether there is at least one live active holder on the card.
func (s *leaseState) hasLive() bool { return len(s.live) > 0 }

// sortedWaiters returns non-winner live active holders most-urgent first
// (INV-arbiter-2, INV-arbiter-3).
func (s *leaseState) sortedWaiters(winnerID string) []*holder {
	waiters := make([]*holder, 0, len(s.live))
	for id, h := range s.live {
		if id == winnerID {
			continue
		}
		waiters = append(waiters, h)
	}
	sort.SliceStable(waiters, func(i, j int) bool {
		if waiters[i].priority != waiters[j].priority {
			return waiters[i].priority < waiters[j].priority
		}
		return waiters[i].start.Before(waiters[j].start)
	})
	return waiters
}

// reap removes a holder by id from whichever set it is in (INV-arbiter-8: a
// reaped holder is no longer a lease holder).
func (s *leaseState) reap(id string) {
	delete(s.live, id)
	delete(s.dead, id)
}

// requestLease applies INV-arbiter-2 and INV-arbiter-3 to a new grant request
// on this card.
//
// requester is the candidate owner. onWinner is the current winner if any (the
// only case where a holder exists to act on). It returns a decision plus the
// refusal reason when refused.
//
//   - accepted: INV-arbiter-7 (no live holder) — onWinner is nil.
//   - yielded:  an existing holder must cooperatively yield for a strictly
//     more-urgent requester (INV-arbiter-3).
//   - refused:  INV-arbiter-2 (equal/lower priority) or INV-arbiter-3 (holder's
//     prior yield window still open and the winner has not offered yield this
//     cycle).
//
// INV-arbiter-11's durable waiting claim is recorded by the refusal path
// (Arbiter.refuse -> store.insertClaim), not consulted here: the claim is the
// durable demand evidence, and the old per-holder refusal stamp (a sticky
// in-cycle branch) was unreachable dead state (schema v4 dropped it).
func (s *leaseState) requestLease(requester, onWinner *holder) (decision, string) {
	if requester == nil {
		// A brand-new owner with no prior row carries no standing state. With
		// no live holder it is granted outright; otherwise it loses to the
		// incumbent until it holds a lease.
		if onWinner == nil {
			return decisionAccepted, ""
		}
		return decisionRefused, refusalKindNotReady
	}

	// INV-arbiter-7: no live holder -> grant outright.
	if onWinner == nil {
		return decisionAccepted, ""
	}

	// A RELEASED holder is a deferred-restore anchor (INV-arbiter-5), not a live
	// competitor: its owner already returned the card. With an OPEN flip-hold it
	// is still the anti-flap barrier — it bars fresh work until the hold unlocks
	// (F4c / TestINV5HoldBarsHigherPriority). With no flip-hold (zero or elapsed)
	// it is a plain non-competitor: any fresh work takes the card, including a
	// strictly-more-urgent request (F1: a released row must never starve one, nor
	// invert priority by yielding to a weaker request while starving a stronger).
	if onWinner.released {
		// The flip-hold's anti-flap duty lives in the Acquire cycle
		// (decision.go): demand-conditional and never against stronger demand
		// (operator ruling 2026-10-30). Here a released row is the plain
		// non-competitor the grant path's F2 rule guards.
		return decisionAccepted, ""
	}

	// OPERATOR POLICY 2026-10-31 (the retired system's turn-taking): Coder P1
	// vs Persona-A P1 — the CODER always wins the queue, but the CURRENT persona_a
	// job finishes first. A MANAGED runtime requester at EQUAL priority takes
	// the cooperative-yield path against an EXTERNAL/unit-less holder (persona_a's
	// window-hold class): the render completes at its job boundary and the
	// card changes hands — never a mid-render kill, never a permanent fence.
	if requester.priority == onWinner.priority && requester.role != "" && onWinner.role == "" {
		return decisionYielded, ""
	}

	// INV-arbiter-2: an equal (or lower) priority ACTIVE requester never
	// displaces the holder or requests its yield.
	if !higherPriority(requester.priority, onWinner.priority) {
		return decisionRefused, refusalKindPriorityLow
	}

	// INV-arbiter-3 (operator invariant 2026-10-30 supersedes the "next
	// cycle's offer" clause): a strictly-more-urgent requester ALWAYS takes the
	// yield path. A weaker holder whose cooperative window closed must not send
	// stronger queued work away forever — live failure 2026-10-30: P3 chat
	// inference held a card at 427W while P1 renders starved in wait_claims.
	// The grant path re-arms the holder's yield window (acceptYield) for the
	// stronger request, so the holder still yields at its bounded step.
	return decisionYielded, ""
}

// acceptYield marks the holder cooperatively yielded for the strictly more
// urgent requester (INV-arbiter-3).
func (s *leaseState) acceptYield(id string, yieldFor time.Duration) {
	h, ok := s.live[id]
	if !ok {
		return
	}
	h.yielded = true
	h.yieldUntil = s.now.Add(yieldFor)
	h.phase = LeasePhaseYielded
}

// rejectYield clears a holder's yield (INV-arbiter-3: a yield that is not taken
// reverts to active).
func (s *leaseState) rejectYield(id string) {
	h, ok := s.live[id]
	if !ok {
		return
	}
	h.yielded = false
	h.yieldUntil = time.Time{}
	h.phase = LeasePhaseActive
}
