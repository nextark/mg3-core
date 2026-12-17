package lifecycle

import (
	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
)

// RegistrySelector wires the config registry's runtime facts into the slot
// actor's Selector seam (INV-execution-8):
//
//   - the persona -> model binding (INV-config-10) for the persona-binding
//     clause: the model a job runs on is the model its PERSONA binds to —
//     never a caller model name. It governs LOCAL card selection.
//   - the chain entry's declared registered runtime (INV-config-8's remote
//     slot `model`) for the chain-entry clause: a chain entry declares the
//     runtime it serves; when the queue dispatches a job to an entry, that
//     entry's declared registered runtime serves the job's function there.
//     This is the operator's Device-A carryover rule 6 in data form ("the coder
//     may use model-o or model-coder, whichever is loaded"): the coding function runs
//     on whichever registered runtime its chain entry declares — the frozen
//     remote endpoint serves what it declares, and nothing is loaded on its
//     behalf to satisfy a persona binding.
//
// Both facts are read from the registry; neither is ever inferred or
// defaulted (INV-config-4).
type RegistrySelector struct {
	Reg *config.Registry
}

// Select resolves the runtime key (the model_key the persona binds to) that
// must serve the job. ok=false when the persona is unknown or binds no
// registered model (INV-config-4): an unresolvable binding refuses the offer,
// it is never defaulted. The capability is the requirement statement
// (INV-config-10) and never overrides the binding.
func (s RegistrySelector) Select(persona, capability string) (string, bool) {
	if s.Reg == nil {
		return "", false
	}
	// the no-pin binding (config.ModelCurrent, "whatever model is loaded")
	// resolves to itself: it names no registered model, and refusing it here
	// is what turned every no-pin offer into the 2026-10-31 refusal loop.
	if p, ok := s.Reg.Persona(persona); ok && p.Model() == config.ModelCurrent {
		return config.ModelCurrent, true
	}
	m, ok := s.Reg.ModelForPersona(persona)
	if !ok || m == nil || m.ID() == "" {
		return "", false
	}
	return m.ID(), true
}

// EntryServedRuntime resolves INV-execution-8's chain-entry clause from the
// registry (slot.ChainEntrySelector). declares is true only for a
// runtime-declaring chain entry — a remote slot entry (INV-config-8 `model`):
// its frozen endpoint serves the declared registered runtime for any function
// the queue dispatches there. A local card entry is NOT runtime-declaring
// (declares=false): the persona binding governs LOCAL card selection (a card
// can be loaded with the bound model; a frozen remote endpoint cannot).
// registered is true only when the declared runtime is non-empty AND names a
// registered runtime (INV-config-10): an unknown, unregistered or absent
// declaration is never guessed — the actor answers refused by name.
func (s RegistrySelector) EntryServedRuntime(entry string) (runtimeKey string, declares, registered bool) {
	if s.Reg == nil {
		return "", false, false
	}
	sl, ok := s.Reg.Slot(entry)
	if !ok {
		return "", false, false
	}
	key := sl.Model()
	if key == "" {
		return "", true, false
	}
	if m, ok := s.Reg.Model(key); !ok || m == nil {
		return key, true, false
	}
	return key, true, true
}

// EntryPin resolves INV-execution-8's pin clause from the registry
// (slot.EntryPinSelector): the persona's `card@model` pin on entry
// (INV-config-12; the pin is validated as a registered model at load).
func (s RegistrySelector) EntryPin(persona, entry string) (string, bool) {
	if s.Reg == nil {
		return "", false
	}
	p, ok := s.Reg.Persona(persona)
	if !ok {
		return "", false
	}
	return p.ChainModel(entry)
}

// compile-time check: the registry selector answers every INV-execution-8
// clause of the slot actor's Selector seam.
var (
	_ slot.Selector           = RegistrySelector{}
	_ slot.ChainEntrySelector = RegistrySelector{}
	_ slot.EntryPinSelector   = RegistrySelector{}
)
