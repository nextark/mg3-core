package lifecycle

import (
	"context"
	"log"
)

// Held cards at the actuator (operator 2026-11-14, excluded_runtime-deepseek on the card-2
// and the card-1). A host-RAM-excluded runtime may hold other cards besides its
// own entry (models.json `holds_cards`). The arbiter admits it only once every
// held card is empty (INV-arbiter-12); this plane repeats the proof where the
// state changes, as it does for its own card:
//   - the start proves every held card empty: its resident's and peers' units
//     positively stopped and its free-VRAM floor met;
//   - the drain proves every held card's floor met too, so the lease that ends
//     on it releases both cards;
//   - a restore never starts a resident on a card the live host resident holds.

// heldCardsOf are the cards a runtime holds besides its own entry.
func (m *Manager) heldCardsOf(modelKey string) []string {
	if !m.excl.Excluded(modelKey) {
		return nil
	}
	model, ok := m.reg.Model(modelKey)
	if !ok {
		return nil
	}
	return model.HoldsCards()
}

// heldCardsEmpty is the start's proof for every card the runtime holds: each of
// the card's units answers inactive and its free VRAM meets its floor. An
// unreadable answer is no proof.
func (m *Manager) heldCardsEmpty(ctx context.Context, modelKey string) error {
	for _, card := range m.heldCardsOf(modelKey) {
		units := []string{m.residentUnitOf(card)}
		for _, peer := range m.managedPeersOf(card, "") {
			units = append(units, peer.Name)
		}
		for _, unit := range units {
			if unit == "" {
				continue
			}
			if active, err := m.unitControl.IsActive(ctx, unit); err != nil || active {
				return refuse(CodeGateNotPositive,
					"%q holds card %s, whose unit %s is not positively stopped (active=%v err=%v)", modelKey, card, unit, active, err)
			}
		}
		if err := m.heldFloorMet(ctx, modelKey, card); err != nil {
			return err
		}
	}
	return nil
}

// heldFloorMet proves one held card's free-VRAM floor.
func (m *Manager) heldFloorMet(ctx context.Context, modelKey, card string) error {
	free, err := m.vram.FreeBytes(ctx, card)
	if floor := m.vramFloor(card); err != nil || free < floor {
		return refuse(CodeGateNotPositive,
			"%q holds card %s, whose free-VRAM floor %d bytes is unproven (free %d, read err=%v)", modelKey, card, floor, free, err)
	}
	return nil
}

// RestoreCardHeld is the stop-state reason of a release-side restore the plane
// refused because the live host resident holds the card.
const RestoreCardHeld = "restore_card_held"

// restoreHeld reports, with the host lock held, whether the live host resident
// holds card; the refusal is logged and published like an unproven floor.
func (m *Manager) restoreHeld(card, modelKey string) bool {
	m.reconcileUnitResident()
	if m.hostResident == "" {
		return false
	}
	model, ok := m.reg.Model(m.hostResident)
	if !ok || !model.Holds(card) {
		return false
	}
	log.Printf("restore_refused card=%s runtime=%s reason=%s holder=%s", card, modelKey, RestoreCardHeld, m.hostResident)
	m.emitUnitState(modelKey, PhaseStopped, false, RestoreCardHeld)
	return true
}
