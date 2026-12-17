package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nextark/mg3-core/core/config"
)

// The reasoning switch and strength (the retired gateway's http_payload.py
// normalize_effort, the worker's _common.py enable_thinking and
// _generation_budget.py per-effort allowance), re-homed as ONE shaping step
// at admission — the payload is shaped exactly once, before any surface
// stores it (the chat family: admission.go; the prepared surface:
// prepared.go), beside the LoRA policy. Rules:
//
//  1. `reasoning` (on | off | auto, or the boolean spellings) is the think
//     switch; `reasoning_effort` (none | low | medium | high | xhigh | max —
//     OpenCode's variant `off` is accepted as none) is the strength. Off or
//     none wins over any effort.
//  2. Neither field is forwarded raw. The backend sees
//     `chat_template_kwargs.enable_thinking`, a template-valid
//     `reasoning_effort` (low | medium | high — the model family chat template
//     raises on any other value: the 2026-11-02 `run_failed` 500s) and the
//     persona's `thinking_budget_tokens` (bare or per-effort,
//     config personas.go) when the caller set none.
//  3. Absent fields leave the payload untouched (the model's own default); a
//     malformed value is the named 400, never a silent drop.

// reasoningError is the named admission rejection for a malformed field.
type reasoningError struct{ code, msg string }

func (e *reasoningError) Error() string { return e.msg }

// efforts normalizes the caller's strength to the template vocabulary; "none"
// disables thinking. xhigh/max name the strongest template level. This is the
// DEFAULT vocabulary, used when a model declares no `reasoning_efforts` of its
// own: the model family chat template raises on any value but low|medium|high, so
// xhigh/max name its strongest level (high).
var efforts = map[string]string{
	"none": "none", "off": "none",
	"low": "low", "medium": "medium", "high": "high",
	"xhigh": "high", "max": "high",
}

// mapEffortToVocabulary resolves the caller's strength word to the word a
// model's backend actually accepts. `vocab` is the model's declared
// `reasoning_efforts` (nil/empty means the default model family `efforts` map). The
// OpenAI tier words (none/minimal/low/medium/high/xhigh/max/ultra) are folded
// onto the levels the backend defines, so a consumer asking for a tier the
// backend never named still lands on a level it does accept — never a raw word
// its chat template would raise on (the model-q4 template raises on medium/max).
func mapEffortToVocabulary(word string, vocab []string) string {
	if word == "none" || word == "off" {
		return "none"
	}
	if len(vocab) == 0 {
		if m, ok := efforts[word]; ok {
			return m
		}
		return word
	}
	// Fold the caller's word onto a canonical strength, then pick the closest
	// level the model's vocabulary defines. Strength order: low < medium <
	// high < xhigh < max. A word the vocabulary does not contain maps to the
	// nearest level it does (model-q4: medium->high, max->xhigh). On a tie the
	// stronger level wins: a tier the backend never named folds up to the next
	// level it does define, never down to a weaker one.
	strength := effortStrength(word)
	best, bestDist := "", 1<<30
	for _, v := range vocab {
		d := abs(strength - effortStrength(v))
		// Prefer the closer level; on equal distance prefer the stronger one.
		if d < bestDist || (d == bestDist && effortStrength(v) > effortStrength(best)) {
			best, bestDist = v, d
		}
	}
	return best
}

// knownEffortWord reports whether the caller's effort word is one the gateway
// accepts (the OpenAI tier vocabulary). The model's vocabulary then decides
// which level it lands on; an unknown word is the named 400.
func knownEffortWord(word string) bool {
	switch word {
	case "none", "off", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

// effortStrength ranks an effort word on the low..max strength axis (0 = none).
func effortStrength(word string) int {
	switch word {
	case "none", "off":
		return 0
	case "low", "minimal":
		return 1
	case "medium":
		return 2
	case "high":
		return 3
	case "xhigh", "ultra":
		return 4
	case "max":
		return 5
	}
	return 3 // unknown: treat as high, the common default
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// modes is the think switch's accepted spellings (the retired
// profile_reasoning set); auto means the model's default with thinking on.
var modes = map[string]bool{
	"on": true, "true": true, "1": true, "auto": true,
	"off": false, "false": false, "0": false,
}

// personaDefaults are the persona's reasoning-shaping defaults (operator
// 2026-12-07: "defaults need to be set and applied by us"). The zero value means
// the persona declares no defaults, so a silent payload stays byte-identical
// (INV-config-6). A caller's own field always overrides a default.
type personaDefaults struct {
	reasoning string // the think switch default (on/off/auto); "" = not set
	effort    string // the strength default (low/.../max); "" = not set
	maxTokens int    // the output ceiling default; 0 = not set
}

// shapeReasoning applies the policy to one request payload for the named
// persona (its declared thinking allowance, its model's reasoning-effort
// vocabulary and its reasoning-shaping defaults) and returns the payload to
// store.
func (s *Server) shapeReasoning(payload json.RawMessage, persona string) (json.RawMessage, *reasoningError) {
	var budget config.ThinkingBudget
	var efforts []string
	var defaults personaDefaults
	if p, ok := s.reg.Persona(persona); ok {
		budget = p.ThinkingBudgetTokens()
		defaults = personaDefaults{
			reasoning: p.DefaultReasoning(),
			effort:    p.DefaultReasoningEffort(),
			maxTokens: p.DefaultMaxTokens(),
		}
		if mk := p.Model(); mk != "" {
			if m, ok := s.reg.Model(mk); ok {
				efforts = m.ReasoningEfforts()
			}
		}
	}
	return applyReasoningPolicy(payload, budget, efforts, defaults)
}

// applyReasoningPolicy is the pure policy half. `vocab` is the target model's
// declared reasoning-effort vocabulary (nil/empty = the default model family map);
// `defaults` are the persona's reasoning-shaping defaults (zero = none).
//
// A caller's own `reasoning`, `reasoning_effort` or `max_tokens` field ALWAYS
// wins; a persona default is applied ONLY when the caller left that field unset
// (operator 2026-12-07: "override needs to be possible via call"). A persona
// that declares no defaults leaves a silent payload byte-identical.
func applyReasoningPolicy(payload json.RawMessage, budget config.ThinkingBudget, vocab []string, defaults personaDefaults) (json.RawMessage, *reasoningError) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return nil, &reasoningError{"invalid_payload", "reasoning policy: payload must be a JSON object"}
	}
	rawMode, hasMode := obj["reasoning"]
	rawEffort, hasEffort := obj["reasoning_effort"]
	// The persona's reasoning/effort defaults fill only the fields the caller
	// left unset; a caller's own field always wins (operator 2026-12-07).
	if !hasMode && defaults.reasoning != "" {
		rawMode, hasMode = mustJSON(defaults.reasoning), true
	}
	if !hasEffort && defaults.effort != "" {
		rawEffort, hasEffort = mustJSON(defaults.effort), true
	}
	// The output-ceiling default is applied separately and never triggers the
	// thinking-shaping path on its own (a payload that declares only max_tokens
	// keeps the byte-identical pass-through it has always had, INV-config-6).
	rawMaxTokens, hasMaxTokens := obj["max_tokens"]
	defaultMaxTokens := defaults.maxTokens > 0 && !hasMaxTokens
	if !hasMode && !hasEffort && !defaultMaxTokens {
		// No reasoning field from caller or persona default, and no max_tokens
		// default to inject: byte-identical pass-through.
		return payload, nil
	}
	enabled := true
	if hasMode {
		mode, err := wordField(rawMode)
		on, known := modes[mode]
		if err != nil || !known {
			return nil, &reasoningError{"invalid_reasoning", "reasoning must be on, off or auto"}
		}
		enabled = on
	}
	effort := ""
	if hasEffort {
		word, err := wordField(rawEffort)
		if err != nil || !knownEffortWord(word) {
			return nil, &reasoningError{"invalid_reasoning_effort", "reasoning_effort must be none, off, low, medium, high, xhigh or max"}
		}
		level := mapEffortToVocabulary(word, vocab)
		if level == "none" {
			enabled = false
		} else {
			effort = level
		}
	}
	delete(obj, "reasoning")
	delete(obj, "reasoning_effort")

	// The output ceiling: a caller's max_tokens always wins; the persona's
	// default fills it only when the caller declared none.
	if hasMaxTokens {
		var n int
		if err := json.Unmarshal(rawMaxTokens, &n); err != nil || n < 0 {
			return nil, &reasoningError{"invalid_max_tokens", "max_tokens must be a non-negative integer"}
		}
	} else if defaultMaxTokens {
		obj["max_tokens"] = mustJSON(defaults.maxTokens)
	}

	kwargs := map[string]json.RawMessage{}
	if raw, ok := obj["chat_template_kwargs"]; ok {
		if err := json.Unmarshal(raw, &kwargs); err != nil || kwargs == nil {
			return nil, &reasoningError{"invalid_payload", "chat_template_kwargs must be a JSON object"}
		}
	}
	kwargs["enable_thinking"] = mustJSON(enabled)
	obj["chat_template_kwargs"] = mustJSON(kwargs)
	if enabled {
		if effort != "" {
			obj["reasoning_effort"] = mustJSON(effort)
		}
		if _, set := obj["thinking_budget_tokens"]; !set {
			if n := budget.For(effort); n > 0 {
				obj["thinking_budget_tokens"] = mustJSON(n)
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, &reasoningError{"invalid_payload", fmt.Sprintf("reasoning policy: re-marshal payload: %v", err)}
	}
	return out, nil
}

// wordField decodes a JSON string field as a lower-cased word.
func wordField(raw json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(s)), nil
}

// mustJSON encodes a value the policy built itself (bool, string, int, map of
// raw messages): encoding cannot fail for these shapes.
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("reasoning policy: encode %T: %v", v, err))
	}
	return b
}
