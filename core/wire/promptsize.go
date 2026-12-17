package wire

import (
	"encoding/json"
	"strings"
)

// Prompt size of a chat payload: the ONE estimator of the core (operator
// 2026-12-01 "skip if doesn't fit"). The execution side's context check
// (INV-execution-15's admission discipline, core/execution/lifecycle) and the
// queue's chain-walk fit gate (INV-queue-15's fit clause,
// core/control/queue/fit.go) both read EstimatePromptTokens, so the entry the
// queue offers a job to and the check that would refuse it there can never
// count the same payload two ways.

// EstimatePromptTokens estimates a chat payload's prompt size (~1 token per
// 4 chars — the mg3 estimate heuristic). An unreadable payload estimates
// 0: its validation is the backend's own, and 0 is "unknown" to every reader.
func EstimatePromptTokens(payload json.RawMessage) int {
	var req struct {
		Messages []struct {
			Content   any `json:"content"`
			ToolCalls any `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return 0
	}
	chars := 0
	images := 0
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			// VISION payloads are not text: a base64 image block reaches the
			// model as patch tokens (mmproj), a few thousand per image — not
			// its chars/4 (a 2 MB image would count as ~500 K "tokens" and
			// false-refuse every QC turn: the 2026-11-01 persona_a class). Count
			// each embedded data: payload as one image's worth of tokens.
			if strings.HasPrefix(t, "data:") {
				images++
				return
			}
			chars += len(t)
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	for _, m := range req.Messages {
		walk(m.Content)
		walk(m.ToolCalls)
	}
	return chars/4 + images*imageTokenEstimate
}

// imageTokenEstimate is one embedded image's prompt-token ceiling (the
// vision patch count: a 1024x1024 frame is ~(1024/28)^2 ~ 1327 patches on
// the mmproj; 4096 is the generous ceiling for larger frames). It exists so
// the estimate asks "will this fit?" the way the BACKEND counts, not the way
// a text heuristic counts base64.
const imageTokenEstimate = 4096

// DeclaredOutputTokens is the completion budget the request itself declares:
// `max_completion_tokens` (the current OpenAI spelling) when set, else
// `max_tokens`, else 0 (none declared). A non-positive or unreadable value is
// no declaration.
func DeclaredOutputTokens(payload json.RawMessage) int {
	var req struct {
		MaxCompletion int `json:"max_completion_tokens"`
		Max           int `json:"max_tokens"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return 0
	}
	if req.MaxCompletion > 0 {
		return req.MaxCompletion
	}
	return max(req.Max, 0)
}
