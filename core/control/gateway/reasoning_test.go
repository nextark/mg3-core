package gateway

import (
	"encoding/json"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// The reasoning policy's pure half: what the backend sees for each caller
// spelling, with and without a persona allowance.

func shaped(t *testing.T, body string, budget config.ThinkingBudget) map[string]any {
	t.Helper()
	return shapedVocab(t, body, budget, nil)
}

func shapedVocab(t *testing.T, body string, budget config.ThinkingBudget, vocab []string) map[string]any {
	t.Helper()
	return shapedDefaultsWith(t, body, budget, vocab, personaDefaults{})
}

func shapedDefaultsWith(t *testing.T, body string, budget config.ThinkingBudget, vocab []string, defaults personaDefaults) map[string]any {
	t.Helper()
	out, rerr := applyReasoningPolicy(json.RawMessage(body), budget, vocab, defaults)
	if rerr != nil {
		t.Fatalf("applyReasoningPolicy(%s): %s (%s)", body, rerr.msg, rerr.code)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("shaped payload is not JSON: %v (%s)", err, out)
	}
	return m
}

func thinking(m map[string]any) (any, bool) {
	kw, _ := m["chat_template_kwargs"].(map[string]any)
	v, ok := kw["enable_thinking"]
	return v, ok
}

func TestReasoningPolicyLeavesASilentPayloadUntouched(t *testing.T) {
	t.Parallel()
	in := `{"model":"card-a-q6","messages":[],"max_tokens":4}`
	out, rerr := applyReasoningPolicy(json.RawMessage(in), config.ThinkingBudget{Tokens: 2048}, nil, personaDefaults{})
	if rerr != nil || string(out) != in {
		t.Fatalf("silent payload = %s (%v), want byte-identical pass-through", out, rerr)
	}
}

func TestReasoningPolicyOffAndNoneDisableThinkingAndForwardNoEffort(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"model":"m","reasoning_effort":"off"}`,
		`{"model":"m","reasoning_effort":"none"}`,
		`{"model":"m","reasoning":"off"}`,
		`{"model":"m","reasoning":"off","reasoning_effort":"high"}`, // off wins
	} {
		m := shaped(t, body, config.ThinkingBudget{Tokens: 2048})
		if v, ok := thinking(m); !ok || v != false {
			t.Errorf("%s: enable_thinking = %v, want false", body, v)
		}
		for _, k := range []string{"reasoning", "reasoning_effort", "thinking_budget_tokens"} {
			if _, present := m[k]; present {
				t.Errorf("%s: %q must not reach the backend when thinking is off", body, k)
			}
		}
	}
}

func TestReasoningPolicyForwardsTemplateValidEffortsAndTheAllowance(t *testing.T) {
	t.Parallel()
	perEffort := config.ThinkingBudget{PerEffort: map[string]int{"high": 8192}}
	cases := []struct {
		body, effort string
		budget       config.ThinkingBudget
		wantBudget   float64 // 0 = absent
	}{
		{`{"reasoning_effort":"low"}`, "low", perEffort, 0},
		{`{"reasoning_effort":"HIGH"}`, "high", perEffort, 8192},
		{`{"reasoning_effort":"xhigh"}`, "high", perEffort, 8192},
		{`{"reasoning_effort":"max"}`, "high", config.ThinkingBudget{Tokens: 4096}, 4096},
		{`{"reasoning":"on","reasoning_effort":"medium"}`, "medium", config.ThinkingBudget{}, 0},
		// The caller's own allowance is preserved, never overwritten.
		{`{"reasoning_effort":"high","thinking_budget_tokens":512}`, "high", perEffort, 512},
	}
	for _, c := range cases {
		m := shaped(t, c.body, c.budget)
		if v, ok := thinking(m); !ok || v != true {
			t.Errorf("%s: enable_thinking = %v, want true", c.body, v)
		}
		if m["reasoning_effort"] != c.effort {
			t.Errorf("%s: reasoning_effort = %v, want %q", c.body, m["reasoning_effort"], c.effort)
		}
		if _, present := m["reasoning"]; present {
			t.Errorf("%s: the mg3 switch field must not reach the backend", c.body)
		}
		got, _ := m["thinking_budget_tokens"].(float64)
		if got != c.wantBudget {
			t.Errorf("%s: thinking_budget_tokens = %v, want %v", c.body, m["thinking_budget_tokens"], c.wantBudget)
		}
	}
}

func TestReasoningPolicyModeOnWithoutEffortKeepsTheModelDefaultStrength(t *testing.T) {
	t.Parallel()
	m := shaped(t, `{"reasoning":"auto","chat_template_kwargs":{"custom":1}}`, config.ThinkingBudget{PerEffort: map[string]int{"high": 1}})
	if v, _ := thinking(m); v != true {
		t.Fatalf("enable_thinking = %v, want true", v)
	}
	if _, present := m["reasoning_effort"]; present {
		t.Error("no effort was named: none may be invented")
	}
	if _, present := m["thinking_budget_tokens"]; present {
		t.Error("a per-effort allowance applies to named efforts only")
	}
	if kw := m["chat_template_kwargs"].(map[string]any); kw["custom"] != float64(1) {
		t.Errorf("existing chat_template_kwargs must survive the merge, got %v", kw)
	}
}

func TestReasoningPolicyNamesMalformedValues(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		`{"reasoning_effort":"bogus"}`:                 "invalid_reasoning_effort",
		`{"reasoning_effort":3}`:                       "invalid_reasoning_effort",
		`{"reasoning":"maybe"}`:                        "invalid_reasoning",
		`{"reasoning":true}`:                           "invalid_reasoning",
		`{"reasoning":"on","chat_template_kwargs":[]}`: "invalid_payload",
		`[]`: "invalid_payload",
	}
	for body, want := range cases {
		_, rerr := applyReasoningPolicy(json.RawMessage(body), config.ThinkingBudget{}, nil, personaDefaults{})
		if rerr == nil || rerr.code != want {
			t.Errorf("%s: error = %v, want code %q", body, rerr, want)
		}
	}
}

// The per-model reasoning-effort vocabulary: a model declaring
// `reasoning_efforts` lands the caller's tier on a level its backend accepts,
// never a raw word its chat template would raise on.

func TestModelQ4VocabularyKeepsXhighAndFoldsMediumAndMax(t *testing.T) {
	t.Parallel()
	// The model-q4 family: low | high | xhigh (the template raises on medium/max).
	vocab := []string{"low", "high", "xhigh"}
	cases := map[string]string{
		`{"reasoning_effort":"low"}`:    "low",
		`{"reasoning_effort":"high"}`:   "high",
		`{"reasoning_effort":"xhigh"}`:  "xhigh", // kept, not downgraded
		`{"reasoning_effort":"max"}`:    "xhigh", // folded up, never forwarded raw
		`{"reasoning_effort":"medium"}`: "high",  // folded, never forwarded raw
	}
	for body, want := range cases {
		m := shapedVocab(t, body, config.ThinkingBudget{}, vocab)
		if got := m["reasoning_effort"]; got != want {
			t.Errorf("%s: reasoning_effort = %v, want %q", body, got, want)
		}
	}
}

func TestModelQ4VocabularyOffStillDisablesAndForwardsNoEffort(t *testing.T) {
	t.Parallel()
	vocab := []string{"low", "high", "xhigh"}
	for _, body := range []string{
		`{"reasoning_effort":"off"}`,
		`{"reasoning_effort":"none"}`,
	} {
		m := shapedVocab(t, body, config.ThinkingBudget{}, vocab)
		if on, _ := thinking(m); on != false {
			t.Errorf("%s: enable_thinking = %v, want false", body, on)
		}
		if _, set := m["reasoning_effort"]; set {
			t.Errorf("%s: forwarded reasoning_effort, want none", body)
		}
	}
}

func TestDefaultVocabularyStillFoldsXhighToHigh(t *testing.T) {
	t.Parallel()
	// No declared vocabulary: the model family default — xhigh/max name high.
	for body, want := range map[string]string{
		`{"reasoning_effort":"xhigh"}`: "high",
		`{"reasoning_effort":"max"}`:   "high",
		`{"reasoning_effort":"medium"}`: "medium",
		`{"reasoning_effort":"low"}`:   "low",
	} {
		m := shapedVocab(t, body, config.ThinkingBudget{}, nil)
		if got := m["reasoning_effort"]; got != want {
			t.Errorf("%s: reasoning_effort = %v, want %q", body, got, want)
		}
	}
}

// The persona's reasoning-shaping defaults (operator 2026-12-07): a persona
// declares a default the gateway applies when the caller left that field unset;
// a caller's own field always overrides ("override needs to be possible via
// call"). A persona that declares no defaults leaves a silent payload
// byte-identical.

func TestPersonaDefaultReasoningAppliesWhenCallerSilent(t *testing.T) {
	t.Parallel()
	// Persona default: thinking on at xhigh. Caller sends nothing.
	m := shapedDefaultsWith(t, `{"model":"m","messages":[]}`, config.ThinkingBudget{}, nil,
		personaDefaults{reasoning: "on", effort: "xhigh"})
	if on, _ := thinking(m); on != true {
		t.Errorf("enable_thinking = %v, want true (persona default)", on)
	}
	// xhigh on the default vocabulary folds to high (the model family template's
	// strongest level).
	if got := m["reasoning_effort"]; got != "high" {
		t.Errorf("reasoning_effort = %v, want high (persona default folded)", got)
	}
}

func TestPersonaDefaultReasoningOffDisablesThinking(t *testing.T) {
	t.Parallel()
	m := shapedDefaultsWith(t, `{"model":"m","messages":[]}`, config.ThinkingBudget{}, nil,
		personaDefaults{reasoning: "off"})
	if on, _ := thinking(m); on != false {
		t.Errorf("enable_thinking = %v, want false (persona default off)", on)
	}
	if _, set := m["reasoning_effort"]; set {
		t.Errorf("forwarded reasoning_effort with thinking off, want none")
	}
}

func TestCallerReasoningOverridesPersonaDefault(t *testing.T) {
	t.Parallel()
	// Persona default xhigh; caller asks for low. Caller wins.
	m := shapedDefaultsWith(t, `{"model":"m","reasoning_effort":"low"}`, config.ThinkingBudget{}, nil,
		personaDefaults{effort: "xhigh"})
	if got := m["reasoning_effort"]; got != "low" {
		t.Errorf("reasoning_effort = %v, want low (caller override)", got)
	}
	// Persona default thinking off; caller asks for on. Caller wins.
	m = shapedDefaultsWith(t, `{"model":"m","reasoning":"on"}`, config.ThinkingBudget{}, nil,
		personaDefaults{reasoning: "off"})
	if on, _ := thinking(m); on != true {
		t.Errorf("enable_thinking = %v, want true (caller override)", on)
	}
}

func TestPersonaDefaultMaxTokensAppliesWhenCallerSilent(t *testing.T) {
	t.Parallel()
	m := shapedDefaultsWith(t, `{"model":"m","messages":[]}`, config.ThinkingBudget{}, nil,
		personaDefaults{maxTokens: 4096})
	if got := m["max_tokens"]; got != float64(4096) {
		t.Errorf("max_tokens = %v, want 4096 (persona default)", got)
	}
}

func TestCallerMaxOverridesPersonaDefault(t *testing.T) {
	t.Parallel()
	m := shapedDefaultsWith(t, `{"model":"m","max_tokens":100}`, config.ThinkingBudget{}, nil,
		personaDefaults{maxTokens: 4096})
	if got := m["max_tokens"]; got != float64(100) {
		t.Errorf("max_tokens = %v, want 100 (caller override)", got)
	}
}

func TestPersonaDefaultsAloneDoNotReshapeAMaxTokensOnlyPayload(t *testing.T) {
	t.Parallel()
	// A persona with ONLY a max_tokens default and a caller payload that declares
	// only max_tokens: the caller's field wins and the reasoning fields stay
	// untouched (byte-identical pass-through).
	in := `{"model":"m","max_tokens":4}`
	out, rerr := applyReasoningPolicy(json.RawMessage(in), config.ThinkingBudget{}, nil,
		personaDefaults{maxTokens: 4096})
	if rerr != nil || string(out) != in {
		t.Fatalf("max_tokens-only payload = %s (%v), want byte-identical (caller wins)", out, rerr)
	}
}

func TestPersonaDefaultsAbsentLeavesSilentPayloadUntouched(t *testing.T) {
	t.Parallel()
	// The zero-value defaults: byte-identical pass-through even with a budget.
	in := `{"model":"card-a-q6","messages":[],"max_tokens":4}`
	out, rerr := applyReasoningPolicy(json.RawMessage(in), config.ThinkingBudget{Tokens: 2048}, nil,
		personaDefaults{})
	if rerr != nil || string(out) != in {
		t.Fatalf("silent payload = %s (%v), want byte-identical", out, rerr)
	}
}

func TestCallerMaxTokensMalformedIsNamed(t *testing.T) {
	t.Parallel()
	_, rerr := applyReasoningPolicy(json.RawMessage(`{"reasoning":"on","max_tokens":-1}`),
		config.ThinkingBudget{}, nil, personaDefaults{})
	if rerr == nil || rerr.code != "invalid_max_tokens" {
		t.Errorf("error = %v, want invalid_max_tokens", rerr)
	}
	_, rerr = applyReasoningPolicy(json.RawMessage(`{"reasoning":"on","max_tokens":"big"}`),
		config.ThinkingBudget{}, nil, personaDefaults{})
	if rerr == nil || rerr.code != "invalid_max_tokens" {
		t.Errorf("error = %v, want invalid_max_tokens", rerr)
	}
}
