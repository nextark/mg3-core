package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Persona is one row of the persona table (INV-config-3): the binding table of
// the config registry. "Role" is killed — there is exactly one concept here,
// the PERSONA, the registry's persona runtime entry (operator decision
// 2026-10-25; the same concept mg3's persona_map.json calls a persona).
//
// A persona carries the model it runs on (INV-config-10, required, never
// defaulted), the ordered card chain of eligible execution targets
// (INV-config-12, exactly one field describes eligibility), the capability
// requirements and sampling profile (INV-config-3), and the optional
// persona_map runtime-entry properties (INV-config-10). Every field is exposed
// only through the exported accessor below (INV-config-6).
type Persona struct {
	name            string
	capabilities    []string
	model           string
	cardChain       []string
	cardChainSet    bool
	chainModels     map[string]string
	priority        Priority
	sampling        *Sampling
	neverHardPinned bool

	// Runtime-entry properties (INV-config-10): zero/absent means not set,
	// never a silent policy default.
	runtimePinned        bool
	port                 int
	ownedResponseWait    bool
	thinkingBudgetTokens ThinkingBudget
	rawLane              bool
	memoryIndex          bool
	timeoutSecs          int
	// idleHoldSecs is the G3 warm-window park's bounded hold (the reference's
	// Q6_CONSUMER_POLICIES idle_hold — _execution_registry.py:287-293: "long
	// enough to absorb a real burst, short enough that a quiet card returns
	// to elastic P5 work"; the Q6/conversation class 300s, canaries 30s,
	// render 0). Consumed verbatim (INV-config-6): 0 is a MEANINGFUL value
	// (never park — the render policy), so absence reads 0 exactly and code
	// never invents a policy default.
	idleHoldSecs int
	// runtimeLora is the persona's conversational LoRA adapter (the retired
	// persona_map `runtime_lora` entry — runtime_lora.py's "preload adapters
	// once, enable them per request"): persona-SCOPED, never a model-wide
	// default (operator 2026-10-30: "the persona_n lora only gets used for
	// persona_n persona not globally for q4"). Absent = the persona runs the
	// base model (never defaulted, INV-config-6).
	runtimeLora *RuntimeLora
	// maxContext is the persona's hard context ceiling in tokens (operator
	// 2026-12-05: "no session above 512k", then "hard refuse 256k for when
	// this model is selected"). It is the per-persona admission cap the fit
	// gate reads INSTEAD of the model's own Context() when set: two personas
	// on one model can carry different ceilings (a 512K lane and a 256K lane
	// over the same engine), so the cap is a persona fact, never a model one.
	// Absent (0) = not set: the fit gate falls back to the model's context.
	maxContext int

	maxConcurrentJobsByModel map[string]int
	// personaCache is the Model-Q4 KV spec Packet B's opt-in cache identity mode
	// (an internal design note): "job" (the default — ABSENT
	// reads job, the reader names the default, never "") or "persona_prefix"
	// (the managed boundary derives a stable prefix key instead of the
	// job-scoped one). The spec's "Keep QC off by default" is satisfied by
	// the default, not by a flag someone must remember (INV-config-6: the
	// absent value reads the named default, never a silent policy).
	personaCache string
	// The persona's reasoning-shaping defaults (operator 2026-12-07: "defaults
	// need to be set and applied by us"; a caller's own field always overrides).
	// They are applied by the gateway's reasoning policy at the one shaping
	// point, ONLY when the caller left that field unset — a persona that
	// declares nothing leaves a silent payload byte-identical (INV-config-6: no
	// silent policy default). defaultReasoning is the think switch
	// (on/off/auto); defaultReasoningEffort the strength word; defaultMaxTokens
	// the output ceiling. Empty/0 = not set.
	defaultReasoning       string
	defaultReasoningEffort string
	defaultMaxTokens       int
}

// RuntimeLora is one persona's per-request LoRA adapter declaration. It rides
// the request payload as the backend's own `lora: [{id, scale}]` field (the
// retired core/utils/runtime_lora.py build_request_lora_params shape), enabled
// per request on a backend whose launch preloads the adapter with
// --lora-init-without-apply. The adapter ID is the ENDPOINT's adapter id (the
// --lora load order), declared here verbatim — never inferred or guessed
// (failures.md root 4).
type RuntimeLora struct {
	// Path is the preloaded adapter artifact (the identity evidence; also the
	// documentation of WHICH adapter the id names).
	Path string
	// Scale is the request-time adapter scale (the old utility's spec.scale).
	Scale float64
	// ID is the endpoint's adapter id for Path.
	ID int
}

// RuntimeLora is the persona's per-request LoRA declaration, and whether it
// has one. A persona without one never carries adapter params (the base model
// serves it — persona-scoped, never model-global).
func (p *Persona) RuntimeLora() (*RuntimeLora, bool) {
	if p.runtimeLora == nil {
		return nil, false
	}
	return p.runtimeLora, true
}

// Name is the persona key the registry references it by.
func (p *Persona) Name() string { return p.name }

// Capabilities are the capabilities this persona requires.
func (p *Persona) Capabilities() []string { return p.capabilities }

// Model is the model_key of the model this persona runs on (INV-config-10) —
// the reconfig-only binding of the old persona→MODEL_ID mapping. It is read
// verbatim from the file: an absent binding stays empty and is never defaulted
// or regenerated.
func (p *Persona) Model() string { return p.model }

// ModelCurrent is the no-pin model binding (2026-10-31 operator ruling
// "whatever model is loaded"): the persona runs on whatever model the chosen
// chain target holds and never triggers a model switch. Every runtime
// consumer treats it as "no model identity of its own".
const ModelCurrent = "current"

// ChainModel is the per-device model pin of a chain target (`card@model`
// syntax), or "" when the entry is bare (no pin). A pin is the runtime the
// persona runs on THAT entry, whatever its own binding: on a local card it is
// the swap target exactly like a persona bound to that model; on a remote slot
// it must equal the slot's declared runtime or the offer is refused.
func (p *Persona) ChainModel(entry string) (string, bool) {
	m, ok := p.chainModels[entry]
	return m, ok
}

// CardChain is the ordered list of eligible execution targets (INV-config-12):
// registered card or remote-slot ids, preference order first, never reordered
// at runtime. One entry means a single-card persona.
func (p *Persona) CardChain() []string {
	return append([]string(nil), p.cardChain...)
}

// Priority is the persona's default priority (the scheduling ladder uses it
// when a request declares no priority).
func (p *Persona) Priority() Priority { return p.priority }

// Sampling is the persona's sampling profile, or nil if the file omits it.
func (p *Persona) Sampling() *Sampling { return p.sampling }

// NeverHardPinned reports whether this persona belongs to a workload family
// that may never resolve to a single-card chain (the persona_n/marcus family).
func (p *Persona) NeverHardPinned() bool { return p.neverHardPinned }

// RuntimePinned reports whether the persona pins its runtime exactly (card +
// port); a pinned persona ignores caller-supplied purpose/job-class labels at
// ingress. False means not set (INV-config-10).
func (p *Persona) RuntimePinned() bool { return p.runtimePinned }

// Port is the persona's port override, or 0 when not set (INV-config-10).
func (p *Persona) Port() int { return p.port }

// OwnedResponseWait reports the persona's owned-response-wait property, or
// false when not set (INV-config-10).
func (p *Persona) OwnedResponseWait() bool { return p.ownedResponseWait }

// ThinkingBudgetTokens is the persona's thinking allowance in its file shape
// (a bare token count or a per-effort map), or the zero value when not set
// (INV-config-10).
func (p *Persona) ThinkingBudgetTokens() ThinkingBudget { return p.thinkingBudgetTokens }

// RawLane reports the persona's raw-lane property, or false when not set
// (INV-config-10).
func (p *Persona) RawLane() bool { return p.rawLane }

// MemoryIndex reports the persona's memory-index property, or false when not
// set (INV-config-10).
func (p *Persona) MemoryIndex() bool { return p.memoryIndex }

// TimeoutSecs is the persona's timeout override in seconds, or 0 when not set
// (INV-config-10).
func (p *Persona) TimeoutSecs() int { return p.timeoutSecs }

// MaxContext is the persona's hard context ceiling in tokens (max_context), or
// 0 when not set. When set it is the admission cap the fit gate reads INSTEAD
// of the model's own Context(): a session needing more than the cap is refused
// by the queue's existing fit gate (INV-queue-15), never run. Absent means the
// persona is capped by its model's context (INV-config-6: no silent default).
func (p *Persona) MaxContext() int { return p.maxContext }

// MaxConcurrentJobsOn returns this persona's job limit for a model, or zero
// when only the model's own capacity applies.
func (p *Persona) MaxConcurrentJobsOn(model string) int {
	return p.maxConcurrentJobsByModel[model]
}

// CacheMode is the persona's cache identity mode (persona_cache, Model-Q4 KV
// spec Packet B): "job" when the field is ABSENT (the reader names the
// default — never ""), or the declared "persona_prefix". The managed session
// boundary reads it to decide whether a sessionless job derives its cache
// identity from the job id or from the stable persona prefix key.
func (p *Persona) CacheMode() string {
	if p.personaCache == "" {
		return PersonaCacheJob
	}
	return p.personaCache
}

// The two cache identity modes (persona_cache's closed vocabulary).
const (
	PersonaCacheJob           = "job"
	PersonaCachePersonaPrefix = "persona_prefix"
)

// DefaultReasoning is the persona's default think switch (default_reasoning:
// on/off/auto), or "" when not set. The gateway applies it at the one shaping
// point ONLY when the caller left `reasoning` unset; a caller's own field always
// overrides (operator 2026-12-07: "override needs to be possible via call").
func (p *Persona) DefaultReasoning() string { return p.defaultReasoning }

// DefaultReasoningEffort is the persona's default reasoning-effort word
// (default_reasoning_effort: low/medium/high/xhigh/max), or "" when not set.
// The gateway applies it ONLY when the caller left `reasoning_effort` unset; a
// caller's own field always overrides.
func (p *Persona) DefaultReasoningEffort() string { return p.defaultReasoningEffort }

// DefaultMaxTokens is the persona's default output ceiling in tokens
// (default_max_tokens), or 0 when not set. The gateway applies it ONLY when the
// caller left `max_tokens` unset; a caller's own field always overrides.
func (p *Persona) DefaultMaxTokens() int { return p.defaultMaxTokens }

// IdleHoldSecs is the persona's G3 warm-window park hold in seconds
// (idle_hold_secs, consumed verbatim — the reference's Q6_CONSUMER_POLICIES
// idle_hold: the Q6/conversation class 300, canaries 30, render 0). 0 means
// never park (the render policy): a persona that declares nothing parks
// nothing, and code never invents a policy default (INV-config-6).
func (p *Persona) IdleHoldSecs() int { return p.idleHoldSecs }

// decode reads a persona entry, taking the name from the entry's own "persona"
// key in array form. Object form supplies the name via setID.
func (p *Persona) decode(raw json.RawMessage) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err == nil {
		if _, ok := keys["subjects"]; ok {
			return newConfigError("personas.subjects",
				"the subjects registry was removed (operator ruling 2026-10-28: no authentication); delete the key")
		}
	}
	if string(keys["max_concurrent_jobs_by_model"]) == "null" {
		return newConfigError("personas.max_concurrent_jobs_by_model", "must be an object when present")
	}
	var rr rawPersona
	if err := json.Unmarshal(raw, &rr); err != nil {
		return newConfigError("personas", fmt.Sprintf("invalid persona: %v", err))
	}
	// runtime_lora is a CLOSED three-key declaration (path/scale/id) parsed
	// from the raw object: an unknown key is a named rejection, never a silent
	// ignore (a "pth" typo must never quietly disable the adapter and run the
	// base model). path and id are required — the id is the endpoint's adapter
	// id, declared verbatim and never inferred (failures.md root 4); scale
	// defaults to 1.0 exactly as the retired runtime_lora utility coerced it.
	if rawLora, ok := keys["runtime_lora"]; ok && string(rawLora) != "null" {
		spec, err := decodeRuntimeLora(rawLora)
		if err != nil {
			return err
		}
		p.runtimeLora = spec
	}
	p.name = rr.Name
	p.capabilities = rr.Capabilities
	if rr.Model != nil {
		p.model = *rr.Model
	}
	p.neverHardPinned = rr.NeverHardPinned
	p.priority = buildPriority(rr.Priority, rr.DefaultPriority)
	if rr.Sampling != nil {
		p.sampling = &Sampling{temperature: rr.Sampling.Temperature, topP: rr.Sampling.TopP}
	}
	// INV-config-12: card_chain is the one eligibility field — an ordered,
	// non-empty list. A missing or empty list fails validation naming the gap
	// (the pre-rename route shape is rejected the same way).
	// Chain entries are `<target>` or `<target>@<model>` (2026-10-31 operator
	// rulings): the bare target list stays CardChain()'s shape for every
	// consumer, while an @suffix is the per-device model pin ("on THIS device
	// run THAT model") kept in chainModels.
	p.cardChainSet = rr.CardChain != nil
	p.chainModels = map[string]string{}
	for _, raw := range rr.CardChain {
		name, pin := raw, ""
		if i := strings.IndexByte(raw, '@'); i >= 0 {
			name, pin = raw[:i], raw[i+1:]
		}
		p.cardChain = append(p.cardChain, name)
		if pin != "" {
			p.chainModels[name] = pin
		}
	}

	p.runtimePinned = rr.RuntimePinned
	p.port = rr.Port
	p.ownedResponseWait = rr.OwnedResponseWait
	p.thinkingBudgetTokens = rr.ThinkingBudgetTokens
	p.rawLane = rr.RawLane
	p.memoryIndex = rr.MemoryIndex
	p.timeoutSecs = rr.TimeoutSecs
	// G3's park window (consumed verbatim; 0 = never park — the render
	// policy; INV-config-6: no silent default).
	p.idleHoldSecs = rr.IdleHoldSecs
	// The hard context ceiling (operator 2026-12-05): consumed verbatim, 0 =
	// not set (the fit gate falls back to the model's context).
	p.maxContext = rr.MaxContext
	p.maxConcurrentJobsByModel = rr.MaxConcurrentJobsByModel
	// The cache identity mode (Model-Q4 KV spec Packet B): consumed verbatim,
	// empty reads the named default "job" at the accessor (CacheMode).
	p.personaCache = rr.PersonaCache
	// The reasoning-shaping defaults (operator 2026-12-07): consumed verbatim,
	// empty/0 = not set (the gateway applies them only when the caller left the
	// field unset; a caller's own field always overrides).
	p.defaultReasoning = rr.DefaultReasoning
	p.defaultReasoningEffort = rr.DefaultReasoningEffort
	p.defaultMaxTokens = rr.DefaultMaxTokens
	return nil
}

func (p *Persona) setID(id string) { p.name = id }

// decodeRuntimeLora parses one runtime_lora declaration (see RuntimeLora).
// The key set is closed; the required fields fail named; scale defaults to 1.0.
func decodeRuntimeLora(raw json.RawMessage) (*RuntimeLora, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || keys == nil {
		return nil, newConfigError("personas.runtime_lora",
			"runtime_lora must be an object with path, scale and id")
	}
	for k := range keys {
		if k != "path" && k != "scale" && k != "id" {
			return nil, newConfigError("personas.runtime_lora",
				fmt.Sprintf(`unknown runtime_lora field %q (the key set is path/scale/id)`, k))
		}
	}
	var rr rawRuntimeLora
	if err := json.Unmarshal(raw, &rr); err != nil {
		return nil, newConfigError("personas.runtime_lora", fmt.Sprintf("invalid runtime_lora: %v", err))
	}
	if rr.Path == "" {
		return nil, newConfigError("personas.runtime_lora.path", "runtime_lora.path is required")
	}
	if rr.ID == nil {
		return nil, newConfigError("personas.runtime_lora.id",
			"runtime_lora.id (the endpoint's adapter id) is required; it is never inferred")
	}
	if *rr.ID < 0 {
		return nil, newConfigError("personas.runtime_lora.id", "runtime_lora.id must not be negative")
	}
	spec := &RuntimeLora{Path: rr.Path, Scale: 1.0, ID: *rr.ID}
	if rr.Scale != nil {
		spec.Scale = *rr.Scale
	}
	return spec, nil
}

func decodePersona(raw json.RawMessage) (Persona, error) {
	var p Persona
	err := p.decode(raw)
	return p, err
}

// rawPersona accepts the persona schema (persona, capabilities, model,
// card_chain, sampling, priority, and the runtime-entry properties).
type rawPersona struct {
	Name              string       `json:"persona"`
	Capabilities      []string     `json:"capabilities"`
	Model             *string      `json:"model"`
	CardChain         []string     `json:"card_chain"`
	Priority          *rawPriority `json:"priority"`
	DefaultPriority   int          `json:"default_priority"`
	IdleHoldSecs      int          `json:"idle_hold_secs"`
	MaxConcurrentJobs int          `json:"max_concurrent_jobs"`
	NeverHardPinned   bool         `json:"never_hard_pinned"`
	Sampling          *rawSampling `json:"sampling"`

	MaxConcurrentJobsByModel map[string]int `json:"max_concurrent_jobs_by_model"`

	RuntimePinned        bool                       `json:"runtime_pinned"`
	Port                 int                        `json:"port"`
	OwnedResponseWait    bool                       `json:"owned_response_wait"`
	ThinkingBudgetTokens ThinkingBudget             `json:"thinking_budget_tokens"`
	RawLane              bool                       `json:"raw_lane"`
	MemoryIndex          bool                       `json:"memory_index"`
	TimeoutSecs          int                        `json:"timeout_secs"`
	RuntimeLora          map[string]json.RawMessage `json:"runtime_lora"` // parsed strictly by decodeRuntimeLora
	// MaxContext is the persona's hard context ceiling (operator 2026-12-05):
	// absent or 0 means not set (the fit gate falls back to the model's
	// context). Validated >= 0 at load; a negative value fails by name.
	MaxContext int `json:"max_context"`
	// PersonaCache is the opt-in cache identity mode (Model-Q4 KV spec Packet
	// B): "job" (the default — absent reads job) or "persona_prefix". A value
	// outside the two words fails by name at load.
	PersonaCache string `json:"persona_cache"`
	// The reasoning-shaping defaults (operator 2026-12-07). Empty/0 = not set:
	// the gateway applies them only when the caller left the field unset. A
	// caller's own field always overrides. Validated at load: the switch and
	// effort words are from the accepted vocabularies, the token count >= 0.
	DefaultReasoning       string `json:"default_reasoning"`
	DefaultReasoningEffort string `json:"default_reasoning_effort"`
	DefaultMaxTokens       int    `json:"default_max_tokens"`
}

// rawRuntimeLora is the typed half of the runtime_lora declaration (the
// closed-key check runs on the raw object in decodeRuntimeLora).
type rawRuntimeLora struct {
	Path  string   `json:"path"`
	Scale *float64 `json:"scale"`
	ID    *int     `json:"id"`
}

// rawPriority is the persona priority object. `default` (or the deployed
// `default_priority` spelling) is the persona's default priority; the former
// `interactive_floor` key died with the P2-cap concept (operator ruling
// 2026-10-28) and is not parsed.
type rawPriority struct {
	Default int `json:"default"`
}

type rawSampling struct {
	Temperature float64 `json:"temperature"`
	TopP        float64 `json:"top_p"`
}

// ThinkingBudget is a persona's thinking allowance (persona_map
// thinking_budget_tokens): either a bare token count or a per-effort map such
// as {"medium": 4096}. The zero value means not set (INV-config-10).
type ThinkingBudget struct {
	// Tokens is the bare-count form; 0 when the map form is used or unset.
	Tokens int
	// PerEffort is the per-effort form; nil when the bare form is used or unset.
	PerEffort map[string]int
}

// Set reports whether the file carried a thinking allowance at all.
func (t ThinkingBudget) Set() bool { return t.Tokens != 0 || len(t.PerEffort) > 0 }

// For resolves the allowance for one normalized effort name: the bare count
// applies to every effort, the map form only to the efforts it names
// (0 = no separate allowance — the retired _generation_budget.py rule).
func (t ThinkingBudget) For(effort string) int {
	if t.Tokens > 0 {
		return t.Tokens
	}
	return t.PerEffort[effort]
}

// UnmarshalJSON accepts both file shapes mg3's persona_map uses: a JSON
// integer, or an object mapping effort names to token counts. Anything else is
// a typed decode failure naming the gap.
func (t *ThinkingBudget) UnmarshalJSON(b []byte) error {
	var n int
	if err := json.Unmarshal(b, &n); err == nil {
		*t = ThinkingBudget{Tokens: n}
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("thinking_budget_tokens must be a token count or a per-effort object of token counts")
	}
	*t = ThinkingBudget{PerEffort: m}
	return nil
}

// buildPriority normalizes the contract priority object and the deployed
// default_priority into a Priority. The value is the persona's DEFAULT
// priority: the scheduling ladder reads it when a request declares no priority
// (operator ruling 2026-10-28); a declared 1-5 is honored exactly.
func buildPriority(p *rawPriority, defaultPriority int) Priority {
	if p != nil {
		d := p.Default
		if d == 0 {
			d = defaultPriority
		}
		return Priority{defaultPriority: d}
	}
	return Priority{defaultPriority: defaultPriority}
}

// Priority is a persona's default priority.
type Priority struct {
	defaultPriority int
}

// Default is the persona's default priority (0 when neither spelling is set).
func (p Priority) Default() int { return p.defaultPriority }

// Sampling is a persona's sampling profile.
type Sampling struct {
	temperature float64
	topP        float64
}

// Temperature is the persona's sampling temperature.
func (s Sampling) Temperature() float64 { return s.temperature }

// TopP is the persona's top-p.
func (s Sampling) TopP() float64 { return s.topP }
