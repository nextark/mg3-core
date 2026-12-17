package slot

import (
	"fmt"
	"slices"
)

// QuiescenceProof is the contract's positive quiescence proof
// (docs/contracts/execution.md):
//
//	{"quiescent":true,"idle_slots":["<uuid>"],"active":[]}
//
// Every slot on the card positively reports idle before the lease releases
// (INV-execution-4). The proof producer (core/execution/lifecycle, the
// contract's owner for INV-execution-4) gathers the card's slots: it lists
// every slot on the card in IdleSlots and any busy slot in Active.
type QuiescenceProof struct {
	Quiescent bool     `json:"quiescent"`
	IdleSlots []string `json:"idle_slots"`
	Active    []string `json:"active"`
}

// ValidFor reports whether the proof positively establishes quiescence for the
// actor's own slot: quiescent=true, no slot active, and the actor's own slot
// among the positively idle slots. A missing, partial or contradictory proof
// is not positive — the check fails closed (a failed proof blocks the release
// and the completion signal, INV-execution-4/11). Completeness across a
// multi-slot card is the producer's obligation; the actor enforces its own
// slot's positive idle report and that nothing is active.
func (p QuiescenceProof) ValidFor(slotID string) error {
	if !p.Quiescent {
		return fmt.Errorf("quiescence proof is not positive (quiescent=false) for slot %s", slotID)
	}
	if len(p.Active) > 0 {
		return fmt.Errorf("quiescence proof reports active slots %v on the card of %s", p.Active, slotID)
	}
	if !slices.Contains(p.IdleSlots, slotID) {
		return fmt.Errorf("quiescence proof does not positively report slot %s idle (idle_slots=%v)", slotID, p.IdleSlots)
	}
	for _, s := range p.IdleSlots {
		if s == "" {
			return fmt.Errorf("quiescence proof carries an empty idle slot id (idle_slots=%v)", p.IdleSlots)
		}
	}
	return nil
}
