package wire

import (
	"fmt"
	"math"
)

// Generation telemetry record (INV-execution-13, D20 §3.1).
//
// One record per accepted generation, carried on the D15 job.result event as
// an optional `timings` object beside the retained payload and stored with the
// job. It is recorded data, not routing input: the model and card fields are
// the opaque identities that served the generation (like Result.ExecutedRuntime
// they are compared/rolled up, never interpreted — INV-config-5).
//
// MISSING timings is valid: the completion is accepted and the record is
// written as unknown (never rejected). MALFORMED timings — negative,
// non-finite, or contradictory values — is a wire error and the completion is
// rejected at the boundary (Result.Validate), the same discipline as the
// INV-execution-11 malformed-signal rejection.

// KVClassAtStart values (closed set): the KV cache class observed when the
// generation started. "unknown" is the explicit unknown — a recorder that
// cannot classify reports unknown, never an empty value.
const (
	KVClassWarm    = "warm"
	KVClassParked  = "parked"
	KVClassCold    = "cold"
	KVClassUnknown = "unknown"
)

// Timings is the INV-execution-13 telemetry record for one generation. Token
// counts are integral; all durations/rates/timestamps are finite non-negative
// numbers (durations in milliseconds, timestamps in fractional Unix seconds,
// rates in tokens per second).
type Timings struct {
	PromptTokens    int64   `json:"prompt_tokens"`
	CachedTokens    int64   `json:"cached_tokens"`
	GeneratedTokens int64   `json:"generated_tokens"`
	TTFTMs          float64 `json:"ttft_ms"`
	PrefillMs       float64 `json:"prefill_ms"`
	DecodeMs        float64 `json:"decode_ms"`
	DecodeTPS       float64 `json:"decode_tps"`
	PrefillTPS      float64 `json:"prefill_tps"`
	SwitchMs        float64 `json:"switch_ms"`
	KVClassAtStart  string  `json:"kv_class_at_start"`
	Model           string  `json:"model"`
	Card            string  `json:"card"`
	StartedAt       float64 `json:"started_at"`
	FinishedAt      float64 `json:"finished_at"`
}

// Validate checks the record against the D20 §3.1 rules exactly:
//
//   - every numeric is finite and non-negative;
//   - cached_tokens <= prompt_tokens (a cached prompt token is a prompt token);
//   - kv_class_at_start is one of warm|parked|cold|unknown (closed set; the
//     explicit "unknown" is how a recorder reports no classification — an
//     empty value is malformed, never silently read as unknown).
//
// It enforces no other rule: model/card are opaque recorded identities and are
// not validated here, and the record carries no cross-field timing arithmetic
// (the estimator owns inference, INV-queue-16).
func (t Timings) Validate() error {
	if t.PromptTokens < 0 {
		return NewWireError("invalid_timings", "prompt_tokens must be non-negative", severityHigh)
	}
	if t.CachedTokens < 0 {
		return NewWireError("invalid_timings", "cached_tokens must be non-negative", severityHigh)
	}
	if t.GeneratedTokens < 0 {
		return NewWireError("invalid_timings", "generated_tokens must be non-negative", severityHigh)
	}
	if t.CachedTokens > t.PromptTokens {
		return NewWireError("invalid_timings", "cached_tokens must not exceed prompt_tokens", severityHigh)
	}
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"ttft_ms", t.TTFTMs},
		{"prefill_ms", t.PrefillMs},
		{"decode_ms", t.DecodeMs},
		{"decode_tps", t.DecodeTPS},
		{"prefill_tps", t.PrefillTPS},
		{"switch_ms", t.SwitchMs},
		{"started_at", t.StartedAt},
		{"finished_at", t.FinishedAt},
	} {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) {
			return NewWireError("invalid_timings", f.name+" must be finite", severityHigh)
		}
		if f.v < 0 {
			return NewWireError("invalid_timings", f.name+" must be non-negative", severityHigh)
		}
	}
	switch t.KVClassAtStart {
	case KVClassWarm, KVClassParked, KVClassCold, KVClassUnknown:
	default:
		return NewWireError("invalid_timings", "kv_class_at_start must be one of warm|parked|cold|unknown, got "+t.KVClassAtStart, severityHigh)
	}
	return nil
}

// Sanitize clamps or drops the IMPOSSIBLE values of a telemetry record so the
// record the producer emits always passes Validate (2026-10-29 wiring-audit
// decision, invariant 1: timing/usage metadata is ADVISORY — the completion
// body is the product and bad telemetry must never cost a good completion its
// terminal; the pre-change behavior rejected the whole completion at the wire
// boundary and silently lost it).
//
// Per-field rules (each note names the field and the numbers — never payload
// content — so the caller can log the sanitization):
//
//   - token counts: negative clamps to 0; cached_tokens exceeding
//     prompt_tokens clamps to prompt_tokens ("a cached prompt token is a
//     prompt token" — the impossible pair is repaired, never fabricated
//     upward);
//   - durations/rates/timestamps: non-finite (NaN/Inf — json-unencodable) or
//     negative values drop to 0 (a zero is the record's honest "not
//     reported");
//   - kv_class_at_start outside the closed set (including empty) reads as the
//     explicit "unknown".
//
// Model/Card are opaque recorded identities (INV-config-5) and are never
// touched. A sanitized record is guaranteed Validate() == nil.
func (t *Timings) Sanitize() []string {
	var notes []string
	notef := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }

	for _, c := range []struct {
		name string
		v    *int64
	}{
		{"prompt_tokens", &t.PromptTokens},
		{"cached_tokens", &t.CachedTokens},
		{"generated_tokens", &t.GeneratedTokens},
	} {
		if *c.v < 0 {
			notef("%s clamped %d->0", c.name, *c.v)
			*c.v = 0
		}
	}
	if t.CachedTokens > t.PromptTokens {
		notef("cached_tokens clamped %d->%d (must not exceed prompt_tokens)", t.CachedTokens, t.PromptTokens)
		t.CachedTokens = t.PromptTokens
	}
	for _, f := range []struct {
		name string
		v    *float64
	}{
		{"ttft_ms", &t.TTFTMs},
		{"prefill_ms", &t.PrefillMs},
		{"decode_ms", &t.DecodeMs},
		{"decode_tps", &t.DecodeTPS},
		{"prefill_tps", &t.PrefillTPS},
		{"switch_ms", &t.SwitchMs},
		{"started_at", &t.StartedAt},
		{"finished_at", &t.FinishedAt},
	} {
		if math.IsNaN(*f.v) || math.IsInf(*f.v, 0) {
			notef("%s dropped (non-finite)", f.name)
			*f.v = 0
		} else if *f.v < 0 {
			notef("%s clamped %g->0", f.name, *f.v)
			*f.v = 0
		}
	}
	switch t.KVClassAtStart {
	case KVClassWarm, KVClassParked, KVClassCold, KVClassUnknown:
	default:
		notef("kv_class_at_start %q read as %q", t.KVClassAtStart, KVClassUnknown)
		t.KVClassAtStart = KVClassUnknown
	}
	return notes
}
