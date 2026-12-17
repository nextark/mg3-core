package arbiter

import (
	"sort"
	"strings"
	"time"
)

// HostRefusedClaim is a MANAGED requester's live waiting claim whose last
// decision was the host lock (INV-arbiter-12/13): the host RAM fit, or an
// exclusion the host lock names. It is what a polite background consumer of
// host RAM must see to yield to it: such a claim holds no lease and is no
// external claim, so the status read showed it nowhere and it waited out its
// client deadline (2026-11-17, Persona-m's x3 helper beside a an excluded runtime claim). DATA,
// not a decision.
type HostRefusedClaim struct {
	// Card is the exact card id the claim is on.
	Card string
	// Unit is the claim's runtime unit.
	Unit string
	// Priority is the recorded priority, unchanged (INV-queue-4).
	Priority int
	// Why is the kind of the fact that refused it, as the managed_claim
	// line's why= names it (whyKind): host_ram_fit, external_lease_live,
	// excluded_card=…, …
	Why string
	// Since is the claim's original arrival (created_at; a refresh never
	// re-stamps it).
	Since time.Time
}

// HostRefusedClaims enumerates the managed claims standing refused on the
// host lock, in card then arrival order. The refusal is the arbiter's own last
// decision for that (card, owner, job) — the record its managed_claim line is
// written from — joined to the live, unwithdrawn waiting claims, so a wait
// that ended (granted, withdrawn, lapsed) is never reported. Side-effect-free;
// any store error fails the whole read.
func (a *Arbiter) HostRefusedClaims() ([]HostRefusedClaim, error) {
	a.mu.Lock()
	a.beginHold()
	defer a.mu.Unlock()
	out := []HostRefusedClaim{}
	cards, err := a.store.claimCards()
	if err != nil {
		return nil, err
	}
	now := a.now()
	for _, card := range cards {
		claims, err := a.store.waitClaimsView(card, now, a.claimFresh(card))
		if err != nil {
			return nil, err
		}
		for _, c := range claims {
			if c.Withdrawn || c.Unit == "" {
				continue
			}
			outcome, why, _ := strings.Cut(a.managedOutcome[card+"|"+c.OwnerID+"|"+c.JobID], "|")
			if outcome != refusalKindHostLock {
				continue
			}
			out = append(out, HostRefusedClaim{Card: card, Unit: c.Unit, Priority: c.Priority, Why: why, Since: c.CreatedAt})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Card != out[j].Card {
			return out[i].Card < out[j].Card
		}
		return out[i].Since.Before(out[j].Since)
	})
	return out, nil
}
