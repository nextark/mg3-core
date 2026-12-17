package config

import (
	"encoding/json"
	"fmt"
)

// validate runs the cross-file reference checks (INV-config-4/3) after the
// three files are loaded: every referenced model, card, slot and capability
// must exist; a persona carries its model (INV-config-10) and a well-formed
// card chain (INV-config-12); the persona_n/marcus family may never resolve to a
// single-card chain. The queue block's knobs (the band wait windows among
// them) are parsed by Load, each naming its field. A failure names the exact gap.
func (r *Registry) validate(queue json.RawMessage) error {
	if err := r.validateModels(); err != nil {
		return err
	}
	if err := r.validateCards(); err != nil {
		return err
	}
	if err := r.validatePersonas(); err != nil {
		return err
	}
	return nil
}

// validateModels checks each model's physical facts are present and sane
// (INV-config-1) and records the capability universe the models provide.
func (r *Registry) validateModels() error {
	if len(r.models) == 0 {
		return newConfigError("models", "at least one model is required")
	}
	r.capabilities = capabilityUniverse(r.models)
	for _, m := range r.models {
		if m.id == "" {
			return newConfigError("models", "each model must have an id")
		}
		if m.path == "" {
			return newConfigError(fmt.Sprintf("models.%s", m.id), "path is required")
		}
		if m.quantization == "" {
			return newConfigError(fmt.Sprintf("models.%s", m.id), "quantization is required")
		}
		if m.context <= 0 {
			return newConfigError(fmt.Sprintf("models.%s", m.id), "context must be a positive integer")
		}
		if m.kvType == "" {
			return newConfigError(fmt.Sprintf("models.%s", m.id), "kv_type is required")
		}
		// Size is optional — the retired registry's own shape
		// (runtime_serving/config/llm/device-a-text.json registers models with
		// {model, context_tokens} and no size). When declared it must be
		// positive; absent reads as unknown.
		if m.sizeBytes < 0 {
			return newConfigError(fmt.Sprintf("models.%s", m.id), "size (size_bytes or size_mb) must be positive when declared")
		}
		if err := validateReasoningEfforts(m); err != nil {
			return err
		}
		if m.maxConcurrentJobs < 0 {
			return newConfigError(fmt.Sprintf("models.%s.max_concurrent_jobs", m.id),
				"max_concurrent_jobs must not be negative (absent or 0 reads 1, the serial floor)")
		}
		// The TOTAL concurrent-context budget (operator 2026-12-05): 0 = no budget
		// (the capacity gate is the whole gate); a negative value is broken config.
		if m.kvBudgetTokens < 0 {
			return newConfigError(fmt.Sprintf("models.%s.kv_budget_tokens", m.id),
				"kv_budget_tokens must not be negative (absent or 0 reads no budget)")
		}
		// The runtime-level default ceiling (operator 2026-12-06): 0 = no cap (the
		// model's own context is the ceiling); a negative value is broken config.
		if m.defaultRouteContext < 0 {
			return newConfigError(fmt.Sprintf("models.%s.default_route_context", m.id),
				"default_route_context must not be negative (absent or 0 reads no runtime-level cap)")
		}
		// The per-model demand-start readiness ceiling (CORE_REQUESTS 2026-12-12):
		// 0 = not declared (the plane keeps the backendReadyWait fallback); a
		// negative value is broken config.
		if m.readyWaitSecs < 0 {
			return newConfigError(fmt.Sprintf("models.%s.ready_wait_secs", m.id),
				"ready_wait_secs must not be negative (absent or 0 reads the default backendReadyWait)")
		}
	}
	return nil
}

// reasoningEffortWords is the closed vocabulary a model's `reasoning_efforts`
// may name. The on/off (thinking) switch is universal and never listed; these
// are the strength words a backend's chat template or reasoning parser accepts.
// A model declaring a word outside this set is a config error by name.
var reasoningEffortWords = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// validateReasoningEfforts checks a model's declared reasoning-effort words are
// from the closed vocabulary and non-empty when present.
func validateReasoningEfforts(m *Model) error {
	field := fmt.Sprintf("models.%s.reasoning_efforts", m.id)
	if len(m.reasoningEfforts) == 0 {
		return nil // absent: the gateway uses its default vocabulary
	}
	seen := map[string]bool{}
	for _, w := range m.reasoningEfforts {
		if !reasoningEffortWords[w] {
			return newConfigError(field, fmt.Sprintf("%q is not a recognized reasoning-effort word", w))
		}
		if seen[w] {
			return newConfigError(field, fmt.Sprintf("%q is listed twice", w))
		}
		seen[w] = true
	}
	return nil
}

// validateCards checks each card's identity facts are present and sane
// (INV-config-2) and that a resident model key, when named, exists.
func (r *Registry) validateCards() error {
	if len(r.cards) == 0 {
		return newConfigError("cards", "at least one card is required")
	}
	for _, c := range r.cards {
		if c.id == "" {
			return newConfigError("cards", "each card must have an id")
		}
		// INV-config-2: the operator-pinned GPU identity must be present and
		// verbatim. A missing piece is the gap; it is never defaulted from the
		// registry id or regenerated.
		if c.uuid == "" {
			return newConfigError(fmt.Sprintf("cards.%s", c.id),
				"uuid is required (operator-pinned GPU identity, INV-config-2)")
		}
		if c.shortBDF == "" && c.longBDF == "" {
			return newConfigError(fmt.Sprintf("cards.%s", c.id),
				"bdf is required (operator-pinned GPU identity, INV-config-2)")
		}
		if c.vramFloorMB <= 0 {
			return newConfigError(fmt.Sprintf("cards.%s", c.id), "vram floor is required and must be positive")
		}
		if c.residentLane == "" {
			return newConfigError(fmt.Sprintf("cards.%s", c.id), "resident_lane is required")
		}
		if c.residentModelKey != "" {
			if _, ok := r.models[c.residentModelKey]; !ok {
				return newConfigError(fmt.Sprintf("cards.%s.resident_model_key", c.id),
					fmt.Sprintf("points at model %q which is not defined", c.residentModelKey))
			}
		}
	}
	return nil
}

// validateHoldsCards checks every `holds_cards` declaration (operator
// 2026-11-14): only a host-RAM-excluded model with a unit holds other cards (the
// host lock is what keeps them empty), it runs on a card of its own, and each
// held card is registered, named once and not one that serves it. It runs after
// the units are parsed.
func (r *Registry) validateHoldsCards() error {
	for _, m := range r.models {
		if !m.holdsCardsSet {
			continue
		}
		field := fmt.Sprintf("models.%s.holds_cards", m.id)
		if len(m.holdsCards) == 0 {
			return newConfigError(field, "must name at least one card when present")
		}
		if !m.hostRAMExclusion || r.units[m.id] == nil {
			return newConfigError(field, "only a host-RAM-excluded model with a unit may hold other cards")
		}
		own := false
		for _, c := range r.cards {
			own = own || c.Serves(m.id)
		}
		if !own {
			return newConfigError(field, "no card serves this model, so it has no entry to run on")
		}
		seen := map[string]bool{}
		for _, card := range m.holdsCards {
			c, ok := r.cards[card]
			if !ok {
				return newConfigError(field, fmt.Sprintf("names card %q which is not defined", card))
			}
			if seen[card] {
				return newConfigError(field, fmt.Sprintf("names card %q twice", card))
			}
			seen[card] = true
			if c.Serves(m.id) {
				return newConfigError(field, fmt.Sprintf("names card %q, which serves the model itself (its own entry)", card))
			}
		}
	}
	return nil
}

// validatePersonas checks each persona's bindings resolve (INV-config-4/3):
// the model binding must name a registered model (INV-config-10; required in
// the canonical personas.json schema, never defaulted), the card chain must be
// a non-empty list of registered cards or slots with no duplicates
// (INV-config-12), the capabilities must be provided by the models, the
// persona_n/marcus family must not resolve to a single-card chain, and the
// runtime-entry properties must be typed and in range where present
// (INV-config-10). A failure names the exact gap.
func (r *Registry) validatePersonas() error {
	if len(r.personas) == 0 {
		return newConfigError("personas", "at least one persona is required")
	}
	for _, p := range r.personas {
		if p.name == "" {
			return newConfigError("personas", "each persona must have a name")
		}
		// INV-config-10: the model binding is required and never defaulted;
		// a named binding must always resolve. The `current` sentinel (2026-
		// 10-31 operator ruling, "whatever model is loaded") is the one
		// non-model spelling: it pins nothing and must not resolve here.
		if p.model == "" {
			return newConfigError(fmt.Sprintf("personas.%s.model", p.name),
				"is required (a persona carries the model it runs on, INV-config-10)")
		} else if p.model != ModelCurrent {
			if _, ok := r.models[p.model]; !ok {
				return newConfigError(fmt.Sprintf("personas.%s.model", p.name),
					fmt.Sprintf("points at model %q which is not defined", p.model))
			}
		}
		for model, limit := range p.maxConcurrentJobsByModel {
			if _, ok := r.models[model]; !ok || limit < 1 {
				return newConfigError(fmt.Sprintf("personas.%s.max_concurrent_jobs_by_model.%s", p.name, model),
					"requires a registered model and a positive limit")
			}
		}
		// INV-config-12: an ordered, NON-EMPTY list of resolvable, duplicate-
		// free targets. Both a missing and an explicitly empty chain are
		// broken config at install, each naming its gap (the queue's empty-
		// chain fail-safe is runtime defense-in-depth, not a config shape).
		if !p.cardChainSet {
			return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
				"is required (an ordered, non-empty list of cards or remote slots, INV-config-12)")
		}
		if len(p.cardChain) == 0 {
			return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
				"must name at least one card or remote slot (INV-config-12)")
		}
		seen := map[string]bool{}
		for _, target := range p.cardChain {
			if seen[target] {
				return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
					fmt.Sprintf("contains duplicate entry %q", target))
			}
			seen[target] = true
			// a `<target>@<model>` entry pins that device's model (the pin
			// must resolve like any binding); a local card's pin must be in
			// its ServeSet, or every offer to it would answer busy forever
			if pin, pinned := p.chainModels[target]; pinned {
				if _, ok := r.models[pin]; !ok {
					return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
						fmt.Sprintf("pins model %q on target %q which is not defined", pin, target))
				}
				if c, ok := r.cards[target]; ok && !c.Serves(pin) {
					return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
						fmt.Sprintf("pins model %q on card %q which does not serve it (resident or swappable peer)", pin, target))
				}
			}
			if _, ok := r.cards[target]; !ok {
				if _, ok := r.slots[target]; !ok {
					return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
						fmt.Sprintf("points at card or remote slot %q which is not defined", target))
				}
			}
		}
		for _, cap := range p.capabilities {
			if !r.capabilities[cap] {
				return newConfigError(fmt.Sprintf("personas.%s.capabilities", p.name),
					fmt.Sprintf("capability %q is not provided by any configured model", cap))
			}
		}
		// INV-config-3's persona_n/marcus rule, chain form: a persona that may
		// never be hard-pinned must resolve to a multi-entry chain. An entry
		// with no chain source at all pins nothing (the deprecated pre-rename
		// shape) and is left as before.
		if p.neverHardPinned && len(p.cardChain) > 0 && len(p.cardChain) < 2 {
			return newConfigError(fmt.Sprintf("personas.%s.card_chain", p.name),
				"a workload family that may never be hard-pinned must resolve to a multi-entry card chain")
		}
		if err := validateRuntimeEntry(p); err != nil {
			return err
		}
	}
	return nil
}

// validateRuntimeEntry checks the optional persona_map runtime-entry
// properties (INV-config-10) where present: zero/absent means not set, so only
// non-zero values are validated, and they must be typed and in range.
func validateRuntimeEntry(p *Persona) error {
	if p.port != 0 && (p.port < 1 || p.port > 65535) {
		return newConfigError(fmt.Sprintf("personas.%s.port", p.name),
			"must be zero (not set) or in the range 1..65535")
	}
	if p.timeoutSecs < 0 {
		return newConfigError(fmt.Sprintf("personas.%s.timeout_secs", p.name),
			"must not be negative (zero means not set)")
	}
	// The hard context ceiling (operator 2026-12-05): 0 = not set (the fit gate
	// falls back to the model's context); a negative value is broken config.
	if p.maxContext < 0 {
		return newConfigError(fmt.Sprintf("personas.%s.max_context", p.name),
			"must not be negative (zero means not set)")
	}
	if tb := p.thinkingBudgetTokens; tb.Set() {
		if tb.Tokens < 0 {
			return newConfigError(fmt.Sprintf("personas.%s.thinking_budget_tokens", p.name),
				"must not be negative (zero means not set)")
		}
		for effort, tokens := range tb.PerEffort {
			if effort == "" || tokens <= 0 {
				return newConfigError(fmt.Sprintf("personas.%s.thinking_budget_tokens", p.name),
					"must map non-empty effort names to positive token counts")
			}
		}
	}
	// The reasoning-shaping defaults (operator 2026-12-07): empty/0 = not set.
	// A set value must be from the accepted vocabulary or a positive count; a
	// broken value fails by name, never silently dropped.
	if p.defaultReasoning != "" && !defaultReasoningWords[p.defaultReasoning] {
		return newConfigError(fmt.Sprintf("personas.%s.default_reasoning", p.name),
			`must be on, off or auto (zero means not set)`)
	}
	if p.defaultReasoningEffort != "" && !reasoningEffortWords[p.defaultReasoningEffort] {
		return newConfigError(fmt.Sprintf("personas.%s.default_reasoning_effort", p.name),
			`must be low, medium, high, xhigh or max (empty means not set)`)
	}
	if p.defaultMaxTokens < 0 {
		return newConfigError(fmt.Sprintf("personas.%s.default_max_tokens", p.name),
			"must not be negative (zero means not set)")
	}
	// The cache identity mode (Model-Q4 KV spec Packet B): empty = not set (the
	// accessor names the default "job"); a declared value must be one of the
	// two words, never a third spelling. A persona that declares the prefix
	// mode carries its canonical name by construction (the persona table keys
	// on it — the row's "must have a canonical name" is satisfied by the
	// registry's own identity).
	if p.personaCache != "" && p.personaCache != PersonaCacheJob && p.personaCache != PersonaCachePersonaPrefix {
		return newConfigError(fmt.Sprintf("personas.%s.persona_cache", p.name),
			"must be job or persona_prefix (absent means job)")
	}
	return nil
}

// defaultReasoningWords is the accepted vocabulary for a persona's
// default_reasoning: the gateway's think-switch spellings (on/off/auto plus the
// boolean forms). A persona default outside this set is a config error by name.
var defaultReasoningWords = map[string]bool{
	"on": true, "true": true, "1": true, "auto": true,
	"off": false, "false": false, "0": false,
}
