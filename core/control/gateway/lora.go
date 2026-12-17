package gateway

import (
	"encoding/json"
	"fmt"

	"github.com/nextark/mg3-core/core/config"
)

// The persona-scoped LoRA policy (operator 2026-10-30: "the persona_n lora only
// gets used for persona_n persona not globally for q4"), enforced at the request
// boundary — the stored payload is shaped exactly once, before any surface
// stores it (the chat family: admission.go; the prepared surface:
// prepared.go). Two rules:
//
//  1. a CALLER never enables an adapter: any caller-supplied `lora` field is
//     stripped from the stored payload. The PERSONA declares its adapter
//     (config personas.runtime_lora — INV-config-10's runtime-entry
//     properties), never the request — the INV-execution-8 "never a caller
//     model name" discipline applied to adapters.
//
//  2. a persona WITH a runtime_lora gets the adapter enabled PER REQUEST as
//     the backend's own payload field `lora: [{id, scale}]` — the retired
//     core/utils/runtime_lora.py build_request_lora_params shape ("preload
//     adapters once, enable them per request") on a backend whose launch
//     preloads the adapter with --lora-init-without-apply (models.json). A
//     persona without one runs the base model: ABSENCE is the unapplied
//     state, never a default adapter.
//
// The backend sees only the payload field; the policy has exactly one owner.

// shapePersonaLora applies the policy to one request payload for the named
// persona (the registry's declared adapter; nil = base model) and returns the
// payload to store. A payload that is not a JSON object is a named error —
// never a silent pass-through of caller adapter params.
func (s *Server) shapePersonaLora(payload json.RawMessage, persona string) (json.RawMessage, error) {
	var spec *config.RuntimeLora
	if p, ok := s.reg.Persona(persona); ok {
		if declared, has := p.RuntimeLora(); has {
			spec = declared
		}
	}
	return applyLoraPolicy(payload, spec)
}

// applyLoraPolicy is the pure policy half (the persona's declared adapter):
// strip any caller `lora`, then enable the declared one per request.
func applyLoraPolicy(payload json.RawMessage, spec *config.RuntimeLora) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("lora policy: payload must be a JSON object")
	}
	delete(obj, "lora")
	if spec != nil {
		entry, err := json.Marshal([]map[string]any{{
			"id":    spec.ID,
			"scale": spec.Scale,
		}})
		if err != nil {
			return nil, fmt.Errorf("lora policy: encode adapter params: %w", err)
		}
		obj["lora"] = entry
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("lora policy: re-marshal payload: %w", err)
	}
	return out, nil
}
